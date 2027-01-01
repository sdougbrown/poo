package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/sdougbrown/poo/core/decide"
	"github.com/sdougbrown/poo/core/prompt"
)

// ToolInfo describes one tool as a session's metadata records it.
//
// It is the tool's name, its side-effect class, its background mode and
// whether repeating it is safe: what a restored session checks the tool
// against.
type ToolInfo struct {
	// Name is the tool's identifier.
	Name string `json:"name"`
	// Class is the tool's side-effect class.
	Class ToolKind `json:"class"`
	// Background is the tool's background mode. A session loaded from
	// the record is incompatible with the current build when a tool's
	// mode changed.
	Background Background `json:"background,omitempty"`
	// Idempotent marks a SideEffecting tool whose repeated execution
	// is safe, so a durable session may replay an interrupted call.
	// A record written before the tool declared itself idempotent says
	// nothing about it, so gaining the flag is not a difference.
	Idempotent bool `json:"idempotent,omitempty"`
}

// ToolSpec describes a tool to the model and to the core.
type ToolSpec struct {
	// Name is the tool's identifier, as the model calls it.
	Name string `json:"name"`
	// Description tells the model what the tool does.
	Description string `json:"description"`
	// Schema is the JSON schema of the arguments, for the model only.
	Schema json.RawMessage `json:"schema"`
	// Class marks a tool that only reads (ReadOnly) or one that changes
	// something (SideEffecting).
	Class ToolKind `json:"class"`
	// PrimaryArg names the argument most likely to drive a doom loop.
	PrimaryArg string `json:"primary_arg,omitempty"`
	// Background says whether the model may run the tool in the
	// background.
	Background Background `json:"background,omitempty"`
	// Idempotent marks a SideEffecting tool whose repeated execution
	// is safe, so a durable session may replay an interrupted call.
	Idempotent bool `json:"idempotent,omitempty"`
}

// ToolKind is the side-effect class of a tool.
type ToolKind string

const (
	// ClassReadOnly marks a tool that cannot change anything.
	ClassReadOnly ToolKind = "read_only"
	// ClassSideEffecting marks a tool that can change the world.
	ClassSideEffecting ToolKind = "side_effecting"
)

// Background says whether a tool call may become a background job.
//
// The zero value is Never, so a tool that says nothing is an ordinary
// synchronous tool.
type Background string

const (
	// BackgroundNever means every call runs in the turn.
	BackgroundNever Background = ""
	// BackgroundAllowed means the model may ask for the call to run in
	// the background, with a "background" argument.
	BackgroundAllowed Background = "allowed"
	// BackgroundAlways means every call runs in the background.
	BackgroundAlways Background = "always"
)

// PrepareEnv is the environment a tool sees while validating arguments.
type PrepareEnv struct {
	Workspace    *Workspace
	WorkspaceEnv map[string]string
	// WorkspaceProjection is the sanitized view of a resolved workspace for
	// tool summaries and evidence: name, effective path, preset and
	// description only. It never carries connection metadata.
	WorkspaceProjection *WorkspaceProjection
	// WorkingDir is the absolute directory the run works in.
	WorkingDir string
	// Remote reports that the call targets a remote workspace. WorkingDir
	// is the host's effective root; path helpers judge paths against it
	// lexically.
	Remote bool
	// LexicalBoundary requires every restricted path check to hold for
	// both the path's cleaned spelling and its resolved target. A host
	// sets it so a spelling outside the effective root is refused even
	// when a symlink resolves it inside.
	LexicalBoundary bool
	// ProtectedPaths are the paths the tool must not touch, already
	// expanded.
	ProtectedPaths []string
	// ReadRoots are the directories outside the working directory the
	// read tool may reach while it is restricted, already expanded.
	// They apply only when RestrictRead is set; an unrestricted read
	// reaches any path.
	ReadRoots []string
	// RestrictRead, RestrictGrep, RestrictEdit, RestrictWrite and
	// RestrictPatch confine the named tools to the working directory.
	RestrictRead  bool
	RestrictGrep  bool
	RestrictEdit  bool
	RestrictWrite bool
	RestrictPatch bool
	// Background reports a background request after shorthand expansion.
	Background bool
	// JobsDisabled reports that background jobs are disabled for the session.
	JobsDisabled bool
	// DisableBackgroundShorthand reports that trailing-& and service shorthand
	// rewriting are disabled for the session.
	DisableBackgroundShorthand bool
	// ScriptsDisabled reports that saved scripts are disabled for the session.
	ScriptsDisabled bool
	// SleepWaitThreshold bounds leading sleep refusal while bounded jobs run.
	// Zero uses DefaultSleepWaitThreshold; negative disables sleep/no-op refusal.
	SleepWaitThreshold time.Duration
	// RunningJobs lists the active run's blocking background jobs in start
	// order. It excludes services and jobs from earlier runs. Nested calls
	// leave the list empty.
	RunningJobs []string
	// Scripts resolves a saved script name for a tool preparing a call.
	Scripts ScriptResolver
	// CodemodeStore is the session's codemode value store, or nil when
	// the tool has none.
	CodemodeStore CodemodeStore
}

// ToolEnv is the environment a tool sees while running.
type ToolEnv struct {
	PrepareEnv
	// SessionID and RunID identify the run.
	SessionID string
	RunID     string
	// Handle is this call's identifier, e.g. "r1".
	Handle string
	// Job is the identifier of the job this call runs as, e.g. "j3". It is
	// empty when the call runs in the turn.
	JobID string
	// Service runs until it exits or the session stops it, without a job timeout.
	Service bool
	// SetDetach publishes the running service's promotion callback. It is
	// nil unless this job's tool supports detachment.
	SetDetach func(fn func(onCommit func(receipt string) error) (string, error))
	// Env is the scrubbed child environment for a subprocess tool.
	Env []string
	// FinalEnv reports that Env is already the final permitted child
	// environment: every permitted scrub, preset and editor default has
	// been applied and the host removed its own credential. A subprocess
	// tool that receives it uses it unchanged instead of rebuilding it
	// from its own rules.
	FinalEnv bool
	// Model is the model the run is speaking to, when the caller knows it.
	//
	// A session that has not switched models fills it in; the zero value
	// means the caller does not know, and a tool falls back to what it was
	// built with.
	Model ModelInfo
	// Decider is the decision model, or nil when there is none.
	Decider decide.Decider
	// History is the record of the session's turns its store retains,
	// or nil when the store cannot read them back. It is how the
	// history tool reads what a compaction retained: the store keeps
	// every original record, and the history is the read side of it.
	History History
	// Nested runs nested tool calls, or nil when this call cannot make
	// one. A call the model made gets the turn's seam, and a background
	// job's call gets one owned by the job, so its tool keeps calling
	// after the run that started the job settled. A nested call's own
	// tool gets none, so the nesting is one call deep.
	Nested NestedCaller
	// Tools are the session's tools, in offer order, so a tool that
	// scripts its siblings can name them for the model.
	Tools []ToolInfo
	// DeferredTools describes offered tools whose wire schemas and prompt
	// guidance are deferred to on-demand lookup via find_tool.
	DeferredTools []DeferredTool
	// Policy is the session's permission policy slot, or nil. A tool that
	// must consult a policy decision without asking the asker chain type
	// asserts an optional interface on it.
	Policy PolicyHook
	// Settings holds the tool's own settings block.
	Settings ToolSettings
	// SetProgress registers a function the core may call to read the call's
	// partial output while it is still running (for example when
	// auto-promoting a foreground call into a background job). Nil when
	// live progress is not tracked.
	SetProgress func(fn func() string)
	// SetInspect registers an optional log path and a concurrent snapshot of
	// the last maxBytes of output. The total distinguishes repeated lines.
	// A negative total means the output is unavailable, not empty.
	// Like SetProgress, it may be nil, and a read can race call completion.
	SetInspect func(logFile string, tail func(maxBytes int) (text string, total int64))
}

// DeferredTool describes a tool whose wire schema and prompt guidance are
// deferred to on-demand lookup via find_tool.
type DeferredTool struct {
	Name        string
	Description string
	Schema      json.RawMessage
	Guidance    string
	Class       ToolKind
	Background  Background
}

// ToolSettings holds the tunable knobs a tool reads.
type ToolSettings struct {
	// BashTimeoutS is the bash tool's timeout for a call, and the ceiling
	// on a call's own `timeout`.
	BashTimeoutS int
	// BashTimeoutMS is the bash tool's timeout in milliseconds. It carries
	// a tool instance's own timeout to a remote host and is used when
	// BashTimeoutS is zero.
	BashTimeoutMS int64
	// ObservationCapChars is the cap on the observation shown to the model.
	ObservationCapChars int
	// ReadOutputCapChars is the cap on the read tool's output.
	ReadOutputCapChars int
	// CodemodeTimeoutS is a codemode script run's wall-clock limit, in
	// seconds.
	CodemodeTimeoutS int
	// CodemodeScriptMaxBytes is the longest script a run accepts.
	CodemodeScriptMaxBytes int
	// CodemodeMaxScriptDepth bounds saved script nesting below the top-level script.
	CodemodeMaxScriptDepth int
	// CodemodeMaxScriptCalls bounds saved script calls per run.
	CodemodeMaxScriptCalls int
	// CodemodeOutputCapChars is the most printed text a codemode run
	// keeps.
	CodemodeOutputCapChars int
	// CodemodeExecSteps is the engine's execution budget.
	CodemodeExecSteps int
	// FetchTimeoutS is the fetch tool's timeout for a call, in seconds.
	FetchTimeoutS int
	// FetchMaxBytes is the largest body one fetch reads.
	FetchMaxBytes int
	// FetchUserAgent is the user agent a fetch sends. Empty means the
	// tool's own generic agent.
	FetchUserAgent string
	// FetchAllowPrivateHosts lifts the fetch tool's refusal of the
	// loopback, link-local and private addresses.
	FetchAllowPrivateHosts bool
}

// NestedCall is one call a tool asks the seam to make.
type NestedCall struct {
	// Tool is the tool's name.
	Tool string
	// Arguments are the call's raw arguments, as the model would have
	// written them.
	Arguments json.RawMessage
}

// NestedResult is what a nested tool call produced.
type NestedResult struct {
	// Handle is the nested call's own handle, e.g. "r7".
	Handle string
	// Tool is the tool that ran.
	Tool string
	// Outcome is the call's outcome, decided by the core.
	Outcome Outcome
	// Text is the recorded result text, with the handle line first.
	Text string
	// Structured is the optional side-channel payload.
	Structured json.RawMessage
	// IsError reports a recoverable failure.
	IsError bool
}

// NestedCaller runs nested tool calls from inside a tool's Call.
//
// A nested call is a tool call a running tool makes. It goes through the
// same path as a call the model makes: the same validation, the
// permission engine, the before-tool hooks, the doom loop and the
// after-tool chain. Call runs a batch in parallel only when every call
// in it is read-only. Each call and result is recorded with the mode
// "nested" and its parent's handle — but its result never enters the
// model's history, and its tool's own environment carries no nested
// caller of its own, so the nesting is one call deep.
type NestedCaller interface {
	// Call runs a batch of nested calls and returns their results in
	// the order of calls. A tool's single call is a batch of one.
	//
	// The batch is validated before any of it is claimed: an entry that
	// names an unknown tool, one of the run's own tools, or a call in
	// the background fails the whole batch, so a typo in a fan-out has
	// no effect.
	//
	// A refused, failed or cancelled nested call is reported as data
	// in the result, not as an error: the caller decides what its
	// script does with a denial. The error result is for the batch that
	// never started at all — an unknown tool, a run that is winding
	// down, a run that was interrupted.
	Call(ctx context.Context, calls []NestedCall) ([]NestedResult, error)
}

// ParallelNestedCaller can also run a batch whose calls the caller has
// chosen to overlap, including side-effecting tools. Validation, permissions,
// recording, cancellation, and result order are the same as for Call.
//
// Overlap is safe only where the calls do not share state. A caller that
// exposes this seam promises the tools it names can run at the same
// time. The edit tool reports a conflict for one resolved path within
// this process. Other tools that write — bash, call_cli, fetch —
// give no such guarantee. A batch that overlaps them writes wherever
// they write, with no signal to the script.
type ParallelNestedCaller interface {
	NestedCaller
	CallParallel(ctx context.Context, calls []NestedCall) ([]NestedResult, error)
}

// Prepared is a validated tool call, ready to run.
type Prepared interface {
	// Summary is a short human-facing description of the call, as the
	// event stream and the transcript show it.
	//
	// A permission ask must not rest on a model-authored description, so
	// a tool may name what its ask shows instead: see AskSummaryer.
	Summary() string
}

// CallClassifier lets a prepared call override its tool's class. The
// classification must stay stable for the lifetime of the call.
type CallClassifier interface {
	CallClass() ToolKind
}

// CallActioner names the prepared action for permission rules.
type CallActioner interface {
	CallAction() string
}

func callClass(tool Tool, prepared Prepared) ToolKind {
	var class ToolKind
	if c, ok := prepared.(CallClassifier); ok {
		class = c.CallClass()
	}
	if class == "" && tool != nil {
		class = tool.Spec().Class
	}
	if class != "" && !class.valid() {
		return ClassSideEffecting
	}
	return class
}

func (class ToolKind) valid() bool {
	return class == ClassReadOnly || class == ClassSideEffecting
}

func callAction(prepared Prepared) string {
	if a, ok := prepared.(CallActioner); ok {
		return a.CallAction()
	}
	return ""
}

// CanonicalKeyer is implemented by a prepared call the core cannot
// re-encode.
//
// The core builds the doom loop's exact key from the prepared call: it
// re-encodes the value as JSON with sorted keys. A prepared call whose
// value marshals to no fields returns its canonical key instead, and a
// call that does neither falls back to its canonicalized raw
// arguments.
type CanonicalKeyer interface {
	// CanonicalKey returns the call's prepared input as a JSON object.
	// Two calls that prepare to the same input return the same key.
	CanonicalKey() json.RawMessage
}

// EvidenceArgumenter is implemented by a prepared call that says which
// of its arguments a decision model may see.
//
// A tool that does not implement it exposes the raw arguments the model
// wrote.
type EvidenceArgumenter interface {
	// EvidenceArguments returns the arguments a decision model may see,
	// as a JSON object.
	EvidenceArguments() json.RawMessage
}

// ChildEnver is implemented by a tool whose child process environment
// composes the workspace preset with the tool's own scrub rules.
type ChildEnver interface {
	// WorkspaceChildEnv builds the final permitted child environment for a
	// remote call: base with set applied once, then the tool's ordinary
	// scrub and defaults.
	WorkspaceChildEnv(base []string, set map[string]string) []string
}

// RemoteArgumenter is implemented by a prepared call whose remote
// arguments differ from the normalized local arguments.
type RemoteArgumenter interface {
	// RemoteArguments returns the effective arguments to send to a remote
	// workspace host.
	RemoteArguments(args json.RawMessage) json.RawMessage
}

// RemoteSettingser is implemented by a tool whose own instance limits
// resolve the settings a remote workspace host runs a call with.
//
// The host's linked tools keep their defaults; the resolved settings carry
// the client tool instance's effective timeout and caps.
type RemoteSettingser interface {
	// RemoteSettings returns the settings a remote host runs one call of
	// this tool with, given the session's settings.
	RemoteSettings(settings ToolSettings) ToolSettings
}

// LocalWorkspaceSurfaceTool is implemented by a tool whose process or file
// effects depend on the session's local working directory and have no
// remote workspace transport. The core refuses it before its local runner
// when a remote workspace is selected by default or inherited.
type LocalWorkspaceSurfaceTool interface {
	// LocalWorkspaceSurface names the surface for the refusal.
	LocalWorkspaceSurface() string
}

// AskSummaryer is implemented by a prepared call whose permission ask
// must show something other than its summary.
//
// The event stream and transcript show the summary, which the model may write.
// Permission decisions need the call itself, not the model's description.
// A tool whose summary comes from its arguments names the call here.
// A tool that does not implement it asks with its summary.
type AskSummaryer interface {
	// AskSummary returns the call's permission-ask text.
	AskSummary() string
}

// PathLister is implemented by a prepared call whose call touches
// paths the call's own arguments carry — a patch names its files in
// the document, not in a path argument. The paths come back in the
// model's own spelling, first one first: a policy that routes a tool's
// outside paths through its asker chain reads them here when the
// tool's ask-outside argument is "path" and the call names no such
// argument.
type PathLister interface {
	// Paths returns the paths the call touches, in the model's own
	// spelling.
	Paths() []string
}

// TargetLister is implemented by a prepared call that resolves the paths
// it writes to. The paths come back absolute, so a reader of them needs
// no working directory of its own — the session's focus reads them to
// learn which repository a call is working in.
//
// A tool that writes no path, or one whose paths it cannot resolve before
// the call runs, does not implement it.
type TargetLister interface {
	// Targets returns the absolute paths the call writes to.
	Targets() []string
}

// Tool is a tool the model can call.
type Tool interface {
	// Spec describes the tool.
	Spec() ToolSpec
	// Prepare decodes and validates raw arguments. It has no side effects.
	Prepare(raw json.RawMessage, env PrepareEnv) (Prepared, error)
	// Call runs the tool.
	Call(ctx context.Context, in Prepared, env ToolEnv) (ToolResult, error)
}

// SpecOptions describes session capabilities that affect a tool's advertised
// schema or parameter descriptions.
type SpecOptions struct {
	// JobsDisabled reports that background jobs are disabled for the session.
	JobsDisabled bool
	// ScriptsDisabled reports that saved scripts are disabled for the session.
	ScriptsDisabled bool
}

// ConfigurableSpecTool is an optional interface for tools whose advertised
// spec adapts to session capabilities.
type ConfigurableSpecTool interface {
	SpecFor(opts SpecOptions) ToolSpec
}

// SessionToolCloser is implemented by a tool that owns per-session resources
// such as retained output files. A session closes its own resources when it
// closes; a tool shared by several sessions keeps the others' resources.
type SessionToolCloser interface {
	CloseSession(sessionID string) error
}

// PromptContributor is implemented by a tool that needs prompt guidance.
//
// A tool left out of the build takes its prompt guidance with it, so the
// prompt never mentions a tool the model cannot call.
type PromptContributor interface {
	// PromptSection renders the tool's own section of the system prompt.
	PromptSection(env prompt.Env) string
}

// PromptVariantContributor is implemented by a tool that offers
// alternative texts for its prompt section.
//
// A tool that implements it keeps the same section name: the variants
// are the alternatives that section's text may take, and the prompt
// renders the one the session's variant names. A tool that does not
// implement it is unaffected.
type PromptVariantContributor interface {
	// PromptVariants renders the tool's section of the system prompt
	// for each variant it offers, keyed by variant name.
	//
	// A variant that is not among them is not offered: the section
	// renders its default text for it.
	PromptVariants(env prompt.Env) map[string]string
}

// ArgNormalizer is implemented by a tool that accepts common argument
// aliases and rewrites them to its canonical schema keys before schema
// validation and Prepare run.
type ArgNormalizer interface {
	// NormalizeArgs rewrites known argument aliases in raw and returns the
	// normalized JSON. Invalid or unrecognized inputs are returned unchanged
	// so schema validation reports the ordinary error.
	NormalizeArgs(raw json.RawMessage) json.RawMessage
}

// ErrJobDetached tells the job runner a service has left containment.
var ErrJobDetached = errors.New("poo: the job was detached")

// ErrJobNotDetachable reports a job that cannot leave the session.
var ErrJobNotDetachable = errors.New("poo: the job is not a detachable service")

// ErrDetachUnsupported reports a detach request the workspace's executor
// cannot satisfy.
var ErrDetachUnsupported = errors.New("detach isn't supported by this workspace's executor")

// BackgroundIntent requests a job when Effective is non-nil or Service is true.
type BackgroundIntent struct {
	Effective json.RawMessage
	Service   bool
}

// BackgroundClassifier recognizes shorthand and service calls in one pass.
// It takes precedence over BackgroundShorthander for top-level calls.
type BackgroundClassifier interface {
	ClassifyBackground(raw json.RawMessage) (BackgroundIntent, error)
}

// DetachableTool declares a capability fixed at session construction.
type DetachableTool interface {
	CanDetachService() bool
}

// BackgroundShorthander is implemented by a tool that can turn a call's
// trailing & into a request for a managed background job.
//
// The core consults the shorthand only for a tool that may run in the
// background, and never for a nested call. It receives the raw arguments
// the model wrote and returns the effective arguments: the command
// rewritten, the reserved background argument left as the model wrote
// it. A non-nil return asks for the job, and the core owns the reserved
// argument — it validates, strips and composes it. A list the tool
// cannot safely translate is a recoverable argument error.
type BackgroundShorthander interface {
	// BackgroundShorthand returns the call's effective arguments, or
	// nil when the call does not end with a shorthand request.
	BackgroundShorthand(raw json.RawMessage) (json.RawMessage, error)
}

// BackgroundableCaller is implemented by a tool whose running call can
// finish under a job without restarting the process, so the core may
// move the call into a session job while it runs.
//
// The core consults it for a top-level call in a tool whose background
// mode allows jobs; the tool.call event carries the answer as
// "backgroundable".
type BackgroundableCaller interface {
	// CanBackgroundRunningCall reports that the tool's running call
	// can finish under a job without restarting.
	CanBackgroundRunningCall() bool
}

// ForegroundTimeouter is optionally implemented by a backgroundable tool
// that knows a call's foreground timeout bound. When a foreground call is
// promoted to a background job, the core extends the job's total timeout
// to twice the foreground bound, capped at the session's job timeout, or
// gives it one foreground bound more when that budget is already spent.
type ForegroundTimeouter interface {
	// ForegroundTimeout returns the call's foreground timeout bound, or
	// zero when the tool has no per-call bound of its own.
	ForegroundTimeout(prepared Prepared, settings ToolSettings) time.Duration
}

// JobTimeouter is optionally implemented by a backgroundable tool that
// knows the job timeout a call asked for. A job's bound is the longer of
// the session's job timeout and the call's ask, capped at MaxJobTimeout:
// an ask extends a job, and never shortens the operator's bound.
type JobTimeouter interface {
	// JobTimeout returns the bound the call asked for, or zero when it
	// asked for none.
	JobTimeout(prepared Prepared, settings ToolSettings) time.Duration
}

// ErrInvalidArgs marks a validation failure. It is recoverable: the model
// sees the message and may correct the call.
type ErrInvalidArgs struct {
	Message     string
	waitRefusal bool
}

func (e *ErrInvalidArgs) Error() string { return e.Message }

// Unwrap exposes ErrWaitRefusal when the error was produced by WaitRefusalf.
func (e *ErrInvalidArgs) Unwrap() error {
	if e.waitRefusal {
		return ErrWaitRefusal
	}
	return nil
}

// InvalidArgsf builds an ErrInvalidArgs with a formatted message.
func InvalidArgsf(format string, args ...any) *ErrInvalidArgs {
	return &ErrInvalidArgs{Message: fmt.Sprintf(format, args...)}
}
