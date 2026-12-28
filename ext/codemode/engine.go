// Package codemode holds the seam a script engine plugs into.
//
// A codemode engine runs model-written scripts whose only capability is
// calling the session's tools. The nested-call seam (poo.NestedCaller)
// makes the calls, so the permission engine and the doom loop judge
// every one of them, and the script's intermediate results never enter
// the model's history. The engine reports the script's output, return
// value, and a summary of nested failures.
//
// An engine is linked by the binary that wants it, like a tool or an
// executor is: what the binary leaves out is not reachable at runtime.
package codemode

import (
	"context"
	"encoding/json"

	"github.com/sdougbrown/poo/core"
)

// Engine runs model-written scripts.
//
// An implementation is a sandboxed language runtime: the script it runs
// can reach nothing but the tool calls the RunOptions hand it. The
// engine enforces the limits, and it reports a script that ran past
// them as a failed run, not as a partial one.
type Engine interface {
	// Run executes one script.
	Run(ctx context.Context, opts RunOptions) (RunResult, error)
}

// RunOptions are one script run's inputs.
type RunOptions struct {
	// Script is the program text.
	Script string
	// Args is the JSON value the script reads as args.
	Args json.RawMessage
	// Input is the JSON value the script reads as input.
	Input json.RawMessage
	// Nested makes the tool calls. The engine hands it the calls the
	// script makes, in batches, and every call it makes is judged and
	// recorded by the session.
	Nested core.NestedCaller
	// Scripts resolves saved codemode scripts for this run, if available.
	Scripts core.ScriptResolver
	// Store is the committed codemode value store at the start of the
	// run, by key. Nil means an empty store.
	Store map[string]json.RawMessage
	// Tools are the session's tools, in offer order. An engine that
	// surfaces the tools to the script by name uses the list; one that
	// takes names as strings ignores it.
	Tools []core.ToolInfo
	// Limits bound the run.
	Limits Limits
}

// Limits bound one script run. A limit of zero takes the engine's own
// default.
type Limits struct {
	// TimeoutS is the wall-clock limit of one run, in seconds.
	TimeoutS int
	// ScriptMaxBytes is the longest script the engine accepts.
	ScriptMaxBytes int
	// MaxScriptDepth bounds nesting below the top-level script (depth zero).
	MaxScriptDepth int
	// MaxScriptCalls bounds total saved script calls across all branches.
	MaxScriptCalls int
	// OutputCapChars is the most printed text a run keeps.
	OutputCapChars int
	// ExecSteps is the engine's own execution budget, in whatever unit
	// the engine counts. A script that spends it is stopped.
	ExecSteps int
}

// RunResult is what one script run produced.
type RunResult struct {
	// Output is the lines the script printed, in order.
	Output []string
	// Truncated is true when the engine cut or dropped printed output at
	// its cap.
	Truncated bool
	// Value is the value the script exited with, as JSON. Nil when the
	// script exited without a value.
	Value json.RawMessage
	// Calls is how many tool calls the script made.
	Calls int
	// FailedCalls counts nested failures, including those the script handled.
	FailedCalls int
	// FailureSamples lists the first failures without their tool output.
	FailureSamples []string
	// ScriptDeps lists distinct nested script revisions in first-use order.
	ScriptDeps []core.ScriptRef
	// StoreWrites lists the net changes a successful run made to the
	// codemode value store. Nil when the run changed nothing or failed.
	StoreWrites *core.CodemodeStoreWrites
}
