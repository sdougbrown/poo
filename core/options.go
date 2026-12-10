package core

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/sdougbrown/poo/core/decide"
	"github.com/sdougbrown/poo/core/prompt"
)

// Option changes a session's options when the session is built.
//
// The options are the session's whole configuration, and an option is a
// typed value: there is no implicit default for the context window, and
// no option that silently changes the loop's behaviour.
type Option func(*Options)

// WithFinish gives the session a typed-result tool.
//
// The schema is the JSON schema the result is validated against. The
// tool is added to the session's tools, and the model is offered it
// alongside the consumer's own tools.
//
// The tool itself is `poo/tool/finish`, which the consumer links; the
// core names the call it recognizes. A session with a finish schema and
// no tool of that name is a construction error, because the model would
// never be offered the tool the schema is for.
func WithFinish(schema json.RawMessage) Option {
	return func(opts *Options) {
		opts.FinishSchema = schema
	}
}

// WithStopCondition adds a stop condition.
//
// The conditions are asked at every turn end, after the whole batch has
// run, and each one that matches ends the run.
func WithStopCondition(c StopCondition) Option {
	return func(opts *Options) {
		opts.StopConditions = append(opts.StopConditions, c)
	}
}

// WithAfterTurn adds an after-turn hook.
//
// The hooks run on every turn, in registration order, and every hook
// still runs even when one of them asks the run to stop.
func WithAfterTurn(h AfterTurnHook) Option {
	return func(opts *Options) {
		opts.AfterTurn = append(opts.AfterTurn, h)
	}
}

// WithBeforeSettle adds a before-settle hook.
//
// The hooks run when the model stopped on its own.
func WithBeforeSettle(h BeforeSettleHook) Option {
	return func(opts *Options) {
		opts.BeforeSettle = append(opts.BeforeSettle, h)
	}
}

// WithBeforeTool adds a before-tool hook.
//
// The hooks run after a call is validated and before it runs, and they
// may refuse the call or answer it themselves.
func WithBeforeTool(h BeforeToolHook) Option {
	return func(opts *Options) {
		opts.BeforeTool = append(opts.BeforeTool, h)
	}
}

// WithPolicy fills the policy slot.
//
// The slot is a before-tool hook that only ever allows or denies, and
// it runs before every other before-tool hook. It is exempt from the
// hook deadline: the permission engine keeps its own chain deadline and
// always returns a decision.
func WithPolicy(h PolicyHook) Option {
	return func(opts *Options) {
		opts.Policy = h
	}
}

// WithAfterTool adds an after-tool hook.
//
// The hooks run after a call ran and before the model sees the result.
// They may keep it, annotate it, replace it or redact it.
//
// A job's chain runs at the job's completion, under the session's own
// context, and never again when the result is delivered.
func WithAfterTool(h AfterToolHook) Option {
	return func(opts *Options) {
		opts.AfterTool = append(opts.AfterTool, h)
	}
}

// WithBeforeRun adds a before-run hook.
//
// The hooks run at the start of every run, before the first request.
// The trigger says what started the run.
func WithBeforeRun(h BeforeRunHook) Option {
	return func(opts *Options) {
		opts.BeforeRun = append(opts.BeforeRun, h)
	}
}

// WithSessionStart adds a session-start hook.
//
// The hook runs once, when the session is built, before the first run.
func WithSessionStart(h SessionStartHook) Option {
	return func(opts *Options) {
		opts.SessionStart = append(opts.SessionStart, h)
	}
}

// WithObserver adds an observer.
//
// The observers see every event, in the session's order. The close waits
// for them for two seconds, and one that is still delivering when that
// budget runs out is given up on: it finishes the call it is in, and no
// further event is handed to it.
func WithObserver(o Observer) Option {
	return func(opts *Options) {
		opts.Observers = append(opts.Observers, o)
	}
}

// WithPrompt changes the session's system prompt.
//
// The mutation is called with the session's prompt builder, after the
// core's own sections, the tools' sections and the Options.Prompt changes
// are in it, and before the session's first run. Several mutations
// compose, in the order they were added, so a consumer may change the
// prompt in as many layers as it needs. PromptBuilder and CheckPrompt
// apply them too, so what a build checks is what the session renders.
//
// A mutation that sets a section changes that section, a mutation that
// removes one takes it away, and a mutation that replaces the prompt
// takes the whole thing over.
func WithPrompt(edit func(*prompt.Builder)) Option {
	return func(opts *Options) {
		opts.withPrompt = append(opts.withPrompt, edit)
	}
}

// WithPromptLoader loads prompt edits for the session's working directory.
// Restore skips the loader when the session already has a recorded prompt.
func WithPromptLoader(load func(dir string) ([]func(*prompt.Builder), error)) Option {
	return func(opts *Options) { opts.loadPrompt = load }
}

// WithSessionAttach sets the function a live session's attached
// subsystems are started by.
//
// The attach runs once per live session — a created one, a resumed
// one, a headless run — after the session's id and working directory
// are final and before the feeds start or the first run runs. A
// restore runs it too, even when the records hold a prompt: the
// attach is not the prompt loader, and a resumed session owns what a
// new one does.
//
// A build that owns an attach of its own — the MCP servers a profile
// selected, say — appends it after the caller's options, so the
// option composes with the build's attach instead of replacing it:
// the build's attach runs first, the caller's second.
func WithSessionAttach(fn AttachFunc) Option {
	return func(opts *Options) { opts.SessionAttach = fn }
}

// AttachFunc attaches a session's own subsystems: the MCP servers its
// profile selected, say, with the processes, tools and feeds they
// bring.
//
// It runs once, inside the session's construction, under the
// session's own lifetime context — never a request's — so a slow
// startup is bounded by the attached subsystem's own bound and not by
// whoever asked for the session. The attach may replace entries in
// the options' tool map (the map is the session's own copy by then)
// and append feeds and prompt edits to the options, but it owns
// nothing the build also owns: a slice the options hold is shared
// with the build, so an attach that appends to one clones it first.
//
// The returned close runs when the session ends, after the feeds and
// the jobs have stopped, and its error joins the close's own result.
// An attach that fails returns no session: whatever it already
// started is closed before the failure is returned, so a failed
// construction owns nothing.
type AttachFunc func(ctx context.Context, a *Attach) (close func() error, err error)

// Attach is what a session hands its attach function.
type Attach struct {
	// SessionID is the session's own identifier: the value a
	// manifest's ${session:id} resolves to.
	SessionID string
	// WorkingDir is the directory the session works in, and the
	// directory its attached processes run in.
	WorkingDir string
	// Options are the options the session is being built from. They
	// are the session's own copy: the tool map may be changed in
	// place, and a shared slice is cloned before it is appended to.
	Options *Options
}

// WithDecider gives the session a decision model.
//
// The model describes the decision model, and it must serve the
// operation its role needs: the systemone one or the decisions one. A
// model that serves neither is a construction error.
//
// The session wraps the decider, so every call writes a record to the
// session's store and emits the decision event.
func WithDecider(model ModelInfo, d decide.Decider) Option {
	return func(opts *Options) {
		opts.DeciderModel = model
		opts.Decider = d
	}
}

// WithPromptVariant sets the prompt variant the session's prompt
// renders in.
//
// The variant names an alternative text for the sections that offer
// one: the base section and the tools' sections. A section that offers
// no alternative for the variant renders its default text, so a
// variant that no section offers changes nothing.
//
// The variant is fixed for the length of a run, like the prompt itself,
// and it may change between the runs.
func WithPromptVariant(name string) Option {
	return func(opts *Options) {
		opts.PromptVariant = name
	}
}

// WithCompactor sets the strategy that compacts the view.
//
// A session without one never enters the compacting state.
func WithCompactor(c Compactor) Option {
	return func(opts *Options) {
		opts.Compactor = c
	}
}

// WithOpening names the persistence mode the session is opened in.
//
// The mode is how the session's records are kept: logged, ephemeral or
// durable. It reaches clients through the live state's identity, so a client
// that did not open the session can still tell what it is looking at.
//
// The option decides the mode only for a caller of New that owns the
// session's record. A session made by config.Runtime.CreateSession or by
// Restore takes the mode its record names, whatever this option says.
func WithOpening(mode string) Option {
	return func(opts *Options) {
		opts.openingMode = mode
	}
}

// WithBudgets sets the run's budgets.
//
// A budget of zero is off, so the zero value of the options means "no
// budget", not "a budget of nothing".
func WithBudgets(maxTurns, maxRunTokens int, maxDuration time.Duration) Option {
	return func(opts *Options) {
		opts.MaxTurns = maxTurns
		opts.MaxRunTokens = maxRunTokens
		opts.MaxDuration = maxDuration
	}
}

// checkFinishTool reports that the session has no tool for its finish
// schema.
//
// The core cannot build the tool: it is `poo/tool/finish`, and the
// dependency rules keep the core away from it. A consumer that names a
// schema links the tool and adds it.
func checkFinishTool(opts *Options) error {
	if len(opts.FinishSchema) == 0 {
		return nil
	}
	if _, ok := opts.Tools[FinishToolName]; !ok {
		return fmt.Errorf("poo: the session has a finish schema but no %q tool", FinishToolName)
	}
	return nil
}
