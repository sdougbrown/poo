package core

import (
	"context"
	"errors"
)

// ErrCompactionUnavailable reports that compaction is disabled or not available
// for the session (for example, no compactor is configured or the strategy is none).
var ErrCompactionUnavailable = errors.New("poo: compaction is unavailable")

// ErrNothingToCompact reports that a compaction found nothing eligible to compact.
var ErrNothingToCompact = errors.New("poo: nothing to compact")

// CompactOptions configures an explicit idle-session compaction.
type CompactOptions struct {
	// Instructions is an optional caller-supplied focus hint passed to
	// strategies that compose a replacement (pointer, mine, summary, handoff).
	Instructions string
	// Strategy optionally overrides the session's configured compaction
	// strategy for this call. Empty uses Options.Compactor.
	Strategy string
}

// Compactor is a strategy that changes the model's view of the history.
//
// A compactor may only change what the model sees, and the change must be
// visible: the store keeps the original history and records what the
// compactor did.
type Compactor interface {
	// ShouldCompact reports whether the view should be compacted before
	// the next request.
	ShouldCompact(view View, budget ContextBudget) bool
	// Compact compacts the view the environment carries.
	Compact(ctx context.Context, in CompactionEnv) (Compaction, error)
}

// CompactionEnv is what the core hands a compactor: the view to compact,
// the run's budget, and the two ways a strategy reaches the model.
//
// The view is the model's history as it stands now, after any compaction,
// so a strategy never summarizes a window the run has moved past.
type CompactionEnv struct {
	// View is the model's history.
	View View
	// Budget is the run's context budget.
	Budget ContextBudget
	// SessionID is the id of the session being compacted, and is empty
	// when the session has none. A replacement that points the model at
	// what the store retains names it, so the model can say what to
	// recover and from where.
	SessionID string
	// HistoryTool reports that the session's tools include the history
	// tool the retention pointer points at.
	HistoryTool bool
	// Compactions is how many compactions this session has run before
	// this one, however many strategies ran them. A strategy that
	// tracks its own progress reads the count here: the strategy
	// instance is shared by every session a runtime builds, so a count
	// it holds is not one session's.
	Compactions int
	// History is the record of the session's turns its store retains,
	// or nil when the store cannot be read back. It is how a strategy
	// extracts what the view no longer holds without reading the whole
	// transcript.
	History History
	// Fork re-sends the last main request with messages appended. It is
	// the cheapest way to ask the model something, and the only way to
	// see what the model itself saw. A strategy that asks about the
	// conversation uses it.
	Fork ForkFunc
	// Ask sends messages of the strategy's own, with nothing before
	// them. It is how a strategy reads the whole current view. A fork
	// cannot: it carries the window of the last main request, and that
	// window cannot be reshaped.
	Ask AskFunc
	// Instructions is an optional caller-supplied focus hint for manual
	// compaction. Strategies that compose a replacement include it.
	Instructions string
	// Manual reports an explicit idle-session compaction requested by a
	// caller rather than the automatic in-run gate.
	Manual bool
}

// ForkOptions is the fork's own request-side asks.
//
// JSON asks the endpoint for a JSON reply, by the response format the
// API supports. The ask rides the request as a top-level parameter, so
// the prefix the endpoint cached is untouched; an API that has no such
// parameter, or an endpoint that refuses the field, fails the request,
// and the strategy can ask again without it.
type ForkOptions struct {
	// JSON asks the endpoint for a JSON reply.
	JSON bool
}

// ForkFunc sends a request that is byte-identical to the last main
// request, apart from the appended messages, the output limit, the
// tool choice, which the fork sets to none, and the response format
// the options ask for.
//
// Core binds it to the transport's Fork and to the last request's
// snapshot, so a strategy cannot build a fork request any other way.
type ForkFunc func(ctx context.Context, appended []Message, maxTokens int, opts ForkOptions) (Reply, error)

// AskFunc sends the messages alone, as a request of the strategy's own.
//
// The request is not a turn: it appends nothing to the history, carries
// no tools, and the run reads nothing it produced.
type AskFunc func(ctx context.Context, messages []Message, maxTokens int) (Reply, error)

// Reply is what a request a strategy made produced.
//
// A strategy that records the reply needs the finish reason. A reply the
// output limit cut short is incomplete, and recording it as if it were
// whole hands the model a truncated note or summary.
type Reply struct {
	// Message is the model's reply.
	Message Message
	// Finish is why the model stopped.
	Finish FinishReason
	// Usage is what the request cost.
	Usage UsageReport
}

// Compaction is what a compactor produced.
//
// Exactly one of the four forms is set. The forms change the model's view
// in different ways, and the core validates which one it got.
type Compaction struct {
	// Strategy names the strategy that produced the compaction.
	Strategy string `json:"strategy"`
	// Replace turns a range of completed turns into visible messages.
	Replace *RangeReplacement `json:"replace,omitempty"`
	// Rewrite changes the content of tool results, by handle.
	Rewrite []ToolResultRewrite `json:"rewrite,omitempty"`
	// Window is a provider-native window: the model's own compacted
	// state, used as it is.
	Window *ProviderWindow `json:"window,omitempty"`
	// End refuses to compact: the run settles with the handoff.
	End *EndRun `json:"end,omitempty"`
	// Side reports what a strategy's own requests did, when it made
	// any. The compaction's record carries it, and the compaction
	// ended event reports it, so a consumer watching compactions sees
	// whether the strategy's asks came back as asked.
	Side *SideRequests `json:"side,omitempty"`
}

// SideRequests reports the requests a strategy made on its own.
type SideRequests struct {
	// Fork reports the request a strategy made by forking the last
	// main request, when it made one.
	Fork *ForkSide `json:"fork,omitempty"`
}

// ForkSide reports one fork a strategy made.
type ForkSide struct {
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

// TurnRange is a range of turns, counting from one.
type TurnRange struct {
	// First is the range's first turn.
	First int `json:"first"`
	// Last is the range's last turn.
	Last int `json:"last"`
}

// RangeReplacement replaces a range of completed turns with messages the
// model can read.
//
// The messages are visible: the model must be able to see that its history
// was replaced, not have it happen silently.
type RangeReplacement struct {
	// Cut is the range of turns the replacement covers.
	Cut TurnRange `json:"cut"`
	// Messages are the messages that replace the range.
	Messages []Message `json:"replacement"`
}

// ToolResultRewrite changes the content of one tool result.
//
// The new content keeps the handle and starts with the compacted marker,
// so the model can tell the result was rewritten.
type ToolResultRewrite struct {
	// Handle is the tool result's handle, e.g. "r1".
	Handle string `json:"handle"`
	// Content is the result's new content.
	Content string `json:"content"`
}

// ProviderWindow is a provider-native compaction: the model's own
// compacted state.
//
// The items are the provider's own, in the order it returned them, and
// the core installs them as they are. A window may retain visible text
// alongside the opaque items, because a provider that compacts a
// conversation keeps the parts of it the model must go on reading; the
// opaque items are what cannot be rebuilt from anything else.
//
// At least one item is required: the compacted state itself. A window
// without one is a window the provider did not produce.
type ProviderWindow struct {
	// Items are the window's blocks, in the provider's order.
	Items []ContentBlock `json:"items"`
}

// EndRun is a compactor's refusal to compact.
//
// The run settles as context_exhausted with the handoff in the settle
// detail, so a consumer can carry the work on.
type EndRun struct {
	// Handoff is the note the next agent picks up.
	Handoff string `json:"handoff"`
}

// NativeCompactor is implemented by a transport that can compact the
// provider's own state.
//
// A provider window is only accepted when it came from the session's own
// transport, because the window is the model's own state and nothing else
// can stand in for it.
type NativeCompactor interface {
	// Compact asks the provider to compact its own state and returns the
	// window it produced and what the request cost. A failure installs no
	// window, and it still reports the request it was billed for.
	Compact(ctx context.Context, in NativeCompaction) (NativeCompactionResult, error)
}

// NativeCompactionResult is what a native compaction produced.
type NativeCompactionResult struct {
	// Window is the provider's compacted state.
	Window ProviderWindow
	// Usage is the accounting the endpoint reported for the request.
	//
	// It is nil when the endpoint reported none, and the core then
	// charges the request the estimate a side request gets.
	Usage *UsageReport
	// Billed reports that the endpoint answered the request, so it
	// charged for it whether or not the answer carried a window.
	//
	// A result that holds a window is an answer, so the core charges it
	// without reading this field. The failure paths are where the field
	// decides. An answer the transport could not turn into a window was
	// still billed, and only the transport can say so. A credential,
	// configuration, connection or status failure never reached the
	// endpoint's own work: it leaves the field unset and costs nothing.
	Billed bool
}

// NativeCompaction is what a native compactor is given.
//
// The view is the model's history as it stands now, and that is the point
// of the call: the last request's snapshot can be a turn behind it, so a
// provider that compacts the snapshot drops the work done since. A
// transport that has to re-encode the window encodes this view; one that
// can compact the same wire prefix it just sent may compare the two and
// reuse it.
type NativeCompaction struct {
	// Model is the model the session is speaking to.
	Model ModelInfo
	// View is the model's history, as it stands now.
	View View
	// Budget is the run's context budget.
	Budget ContextBudget
	// SessionID is the id of the session being compacted, and is empty
	// when the session has none. A transport keys the request's identity
	// by it, so the window the endpoint produces is cached under the
	// session it belongs to.
	SessionID string
}
