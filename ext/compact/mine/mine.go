// Package mine is the mine-and-continue compaction strategy.
//
// The strategy replaces the oldest turns of the view with a context a
// pair of fresh requests constructs: a fork of the last main request
// asks the model what its history must preserve, and a request of the
// strategy's own reads the covered transcript and writes the working
// context a fresh start needs. The conventional strategies summarize
// the conversation forward; this one reconstructs the work, so what
// replaces the cut is shaped by the task rather than by the order it
// happened in. It follows the harnesses that hand a new session a
// pointer at the prior session's transcript and let it mine that
// transcript for what it needs.
//
// The fork is the pointer pass. The model sees the window it just
// worked in, so what it names — the turns, the file paths, the error
// strings, the open threads — steers the mining request's reading. The
// pass is advisory: a reply the output limit cut short still steers,
// because pointers that stop early lose nothing the transcript does not
// still hold, and a fork that fails mines without the pass, because
// the transcript holds what the pass would have named.
//
// The mining request is where the compaction is decided. The model is
// told to construct the context instead of continuing the work, tool
// results are capped, and reasoning blocks are left out. A reply the
// output limit cut short is refused, as a reconstruction that ends
// mid-sentence is not a context to continue from.
//
// The replacement ends with a retention pointer: the store keeps every
// original message, so the text the cut removed is recoverable, and the
// pointer names the session and the turns to recover it from. A
// consumer whose model can read the store serves the recovery; the
// history tool ships beside it for exactly that.
//
// The prompts the requests carry are markdown files under prompts/, so
// they are edited and reviewed as prose. scripts/lint-prompts.sh lints
// them as agent instructions with the rest of the session's prompt text.
package mine

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/ext/compact/internal/cut"
)

// The strategy's constants.
const (
	// Strategy is the name the compaction carries.
	Strategy = "mine"

	// DefaultKeepRecentTokens is how much of the newest history the
	// strategy keeps verbatim. It is under the summary strategy's
	// default: the reconstruction carries the long view, so the verbatim
	// tail only has to hold the live edge of the work.
	DefaultKeepRecentTokens = 12000

	// DefaultMaxTokens is the output limit of the mining request. It
	// sits over the summary strategy's default: a reconstruction of a
	// long session carries the working state of hundreds of turns, and
	// a reconstruction the limit cut short is refused, so the room has
	// to be there.
	DefaultMaxTokens = 32768
)

// Options configure the strategy.
type Options struct {
	// Ratio is the share of the prompt limit at which the strategy
	// mines. Zero means no ratio trigger: the strategy acts when the
	// next answer no longer fits.
	Ratio float64
	// KeepRecentTokens is how much of the newest history the strategy
	// keeps verbatim. It defaults to DefaultKeepRecentTokens.
	KeepRecentTokens int
	// MaxTokens is the output limit of the mining request. It defaults
	// to DefaultMaxTokens.
	MaxTokens int
	// PointerMaxTokens is the output limit of the fork's pointer pass.
	// It defaults to the window-scaled default: the run output limit's
	// own scale, 8192 under a 64k window, 16384 to 128k, 32768 above.
	PointerMaxTokens int
	// Files reports the file a tool call names. It defaults to the file
	// tools poo ships, read, edit and write, with the path in a "path"
	// argument. A consumer whose tools are named otherwise sets it, so
	// the replacement states the files the work touched.
	Files FileOp
}

// FileOp reports the file a tool call names.
type FileOp = cut.FileOp

// Compactor is the mine strategy.
type Compactor struct {
	// ratio is the share of the prompt limit at which the strategy acts.
	ratio float64
	// keepRecent is how much of the newest history the strategy keeps.
	keepRecent int
	// maxTokens is the output limit of the mining request.
	maxTokens int
	// pointerMaxTokens is the output limit of the pointer pass.
	pointerMaxTokens int
	// files reports the file a tool call names.
	files FileOp
	// trigger is the reconstruction trigger the block strategies
	// share: the cut package's own arithmetic.
	trigger cut.Trigger
}

// New returns the mine strategy.
func New(opts Options) *Compactor {
	c := &Compactor{ratio: opts.Ratio, keepRecent: opts.KeepRecentTokens, maxTokens: opts.MaxTokens, pointerMaxTokens: opts.PointerMaxTokens, files: opts.Files}
	if c.keepRecent <= 0 {
		c.keepRecent = DefaultKeepRecentTokens
	}
	if c.maxTokens <= 0 {
		c.maxTokens = DefaultMaxTokens
	}
	if c.files == nil {
		c.files = cut.DefaultFileOp
	}
	c.trigger = cut.Trigger{Ratio: c.ratio, KeepRecent: c.keepRecent, MaxTokens: c.maxTokens, Files: c.files, Marker: "reconstructed", Retention: true}
	return c
}

// Ratio returns the share of the window at which the strategy acts.
func (c *Compactor) Ratio() float64 { return c.ratio }

// KeepRecentTokens returns how much of the newest history the strategy
// keeps verbatim.
func (c *Compactor) KeepRecentTokens() int { return c.keepRecent }

// MaxTokens returns the output limit of the mining request.
func (c *Compactor) MaxTokens() int { return c.maxTokens }

// PointerMaxTokens returns the configured output limit of the pointer
// pass. Zero means the window-scaled default.
func (c *Compactor) PointerMaxTokens() int { return c.pointerMaxTokens }

// forkNeed returns the output limit the fork's pointer pass asks for:
// the configured one, or the window-scaled default when none is set.
// The scale is the run output limit's own, so a small window asks its
// fork for less.
func (c *Compactor) forkNeed(budget core.ContextBudget) int {
	if c.pointerMaxTokens > 0 {
		return c.pointerMaxTokens
	}
	return core.DefaultMaxOutputFor(budget.ContextLimit)
}

// triggerFor returns the reconstruction trigger the budget acts under:
// the trigger the strategy was built with, with the fork's need scaled
// to the budget's window.
func (c *Compactor) triggerFor(budget core.ContextBudget) cut.Trigger {
	t := c.trigger
	t.ForkNeed = c.forkNeed(budget)
	return t
}

// ShouldCompact reports whether the view should be mined.
//
// The strategy acts when the next answer no longer fits and the view
// holds a turn older than the newest one. The need is the larger of the
// run's output limit and the pointer pass's, because the fork re-sends
// the whole window. When the strategy acts the room is under the need,
// so the session's clamp can leave the pass's limit below what it
// asked for: the pass is advisory, and a reply the limit cut short
// mines without the pointers it would have named.
//
// A configured ratio is an explicit override: when it is set, the
// strategy also acts at that share of the prompt limit.
//
// It also acts when the conversation alone exceeds the window: a run
// that starts over the window cannot wait for a turn, because the ratio
// trigger needs a request behind it. The trigger is the cut package's,
// shared with the other block strategies: the same view under the same
// budget reconstructs at the same window fill, whichever strategy runs.
func (c *Compactor) ShouldCompact(view core.View, budget core.ContextBudget) bool {
	return c.triggerFor(budget).ShouldCompact(view, budget)
}

// Compact reconstructs the turns the view can spare and replaces them
// with the reconstruction.
//
// The pointer pass runs first, on a fork of the last main request. The
// pass is best-effort: a fork that fails, or a model that answers with
// a tool call, leaves the reconstruction without steering rather than
// fails the compaction. The transcript holds what the pointers would
// have named, and the cap on the pass's output already bounds what a
// pointer reply can add, so mining blind loses less than not mining at
// all.
func (c *Compactor) Compact(ctx context.Context, in core.CompactionEnv) (core.Compaction, error) {
	if in.Ask == nil {
		return core.Compaction{}, errors.New("mine: there is no request to make")
	}
	messages := in.View.Messages()
	selectRange := cut.Select
	if in.Manual {
		selectRange = cut.SelectManual
	}
	r, ok := selectRange(messages, in.View.Turns(), in.Budget, c.keepRecent)
	if !ok {
		return core.Compaction{}, fmt.Errorf("%w: mine: the newest history fills the tail, so there is nothing older to reconstruct", core.ErrNothingToCompact)
	}
	covered := messages[r.Start:r.End]

	pointers := ""
	var fork *core.ForkSide
	if in.Fork != nil {
		reply, err := in.Fork(ctx, pointerRequest(in.Instructions), c.forkNeed(in.Budget), core.ForkOptions{})
		// The pass is advisory, so a fork that fails mines without it.
		// A tool call is not pointers either: a model that answers with
		// one has not read the ask, and the transcript holds what its
		// reply would have named.
		if err == nil && reply.Finish != core.FinishRefusal && len(reply.Message.ToolCalls()) == 0 {
			pointers = strings.TrimSpace(reply.Message.Text())
		}
		fork = &core.ForkSide{}
		switch {
		case err != nil:
			fork.Error = err.Error()
		case reply.Finish == core.FinishRefusal:
			fork.Error = "the provider refused the pointer pass"
		default:
			fork.Bytes = len(pointers)
			fork.Truncated = reply.Finish == core.FinishLength
			fork.ToolCall = len(reply.Message.ToolCalls()) > 0
		}
	}

	request := miningRequest(covered, pointers, cut.PreviousSummary(messages[:r.Start]), in.Instructions)
	reply, err := in.Ask(ctx, request, c.maxTokens)
	if err != nil {
		return core.Compaction{}, err
	}
	// A reconstruction the output limit cut short is not a context: it
	// ends mid-sentence, and the run that continues from it trusts what
	// it reads. A tool call is not one either.
	if reply.Finish == core.FinishLength {
		return core.Compaction{}, errors.New("mine: the reconstruction hit the output limit and is incomplete")
	}
	if reply.Finish == core.FinishRefusal {
		return core.Compaction{}, errors.New("mine: the provider refused the mining request")
	}
	if len(reply.Message.ToolCalls()) > 0 {
		return core.Compaction{}, errors.New("mine: the mining request called a tool")
	}
	text := strings.TrimSpace(reply.Message.Text())
	if text == "" {
		return core.Compaction{}, errors.New("mine: the model wrote no reconstruction")
	}
	replacement := cut.Marker(r, c.trigger.Marker) + "\n\n" + text
	if files := cut.FileList(c.files, covered); files != "" {
		replacement += "\n\n" + files
	}
	if c.trigger.Retention {
		replacement += "\n\n" + cut.Retention(r.Cut, in.SessionID, in.HistoryTool)
	}
	return core.Compaction{
		Strategy: Strategy,
		Replace: &core.RangeReplacement{
			Cut:      r.Cut,
			Messages: []core.Message{core.NewTextMessage(core.RoleUser, replacement)},
		},
		Side: &core.SideRequests{Fork: fork},
	}, nil
}
