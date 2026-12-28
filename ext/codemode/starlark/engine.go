// Package starlark runs codemode scripts in Starlark.
//
// Starlark is a deterministic Python dialect: no file, network or clock
// builtins, no recursion, and a step budget the interpreter enforces.
// A script's only capability is calling tools: the `call` builtin (and
// its `gather` sibling for a batch of them) go through the nested-call
// seam, so every call the script makes is judged and recorded by the
// session.
package starlark

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	jsonmod "go.starlark.net/lib/json"
	"go.starlark.net/starlark"
	"go.starlark.net/syntax"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/ext/codemode"
	"github.com/sdougbrown/poo/ext/codemode/internal/script"
)

// The engine's own defaults, for the limits a session leaves at zero.
const (
	DefaultTimeoutS       = script.DefaultTimeoutS
	DefaultScriptMaxBytes = script.DefaultScriptMaxBytes
	DefaultMaxScriptDepth = script.DefaultMaxScriptDepth
	DefaultMaxScriptCalls = script.DefaultMaxScriptCalls
	DefaultOutputCapChars = script.DefaultOutputCapChars
	DefaultExecSteps      = 10 * 1000 * 1000
	// MaxGatherWidth is the most calls one gather may fan out to.
	MaxGatherWidth = script.MaxGatherWidth
)

// An exit unwinds one script, not its caller or the shared thread.
type scriptExit struct{ value json.RawMessage }

func (*scriptExit) Error() string { return "codemode: exit" }

// Engine runs codemode scripts in Starlark.
type Engine struct{}

// New returns the Starlark engine.
func New() *Engine { return &Engine{} }

// ScriptLanguage names the script language the engine runs, so the tool
// renders the guidance the engine's scripts need.
func (*Engine) ScriptLanguage() string { return "starlark" }

// state is what the builtins and the run share.
//
// A run's builtins close over the run's state, so two runs share
// nothing. Every builtin runs on the interpreter's own goroutine: the
// seam does the fan-out, so the state needs no lock.
type state struct {
	nested   core.NestedCaller
	ctx      context.Context
	output   script.Output
	feedback script.Feedback
	calls    int
	scripts  script.Scripts
	store    *script.Store
}

// Run executes one script.
func (e *Engine) Run(ctx context.Context, opts codemode.RunOptions) (codemode.RunResult, error) {
	limits, err := script.CheckRun(opts)
	if err != nil {
		return codemode.RunResult{}, err
	}
	if limits.ExecSteps == 0 {
		limits.ExecSteps = DefaultExecSteps
	}

	st := &state{nested: opts.Nested, scripts: script.Scripts{Resolver: opts.Scripts, Limits: limits}, store: script.NewStore(opts.Store)}
	thread := &starlark.Thread{
		Name: "codemode",
		Print: func(_ *starlark.Thread, msg string) {
			st.output.Print(msg, limits.OutputCapChars)
		},
		Load: func(_ *starlark.Thread, _ string) (starlark.StringDict, error) {
			return nil, fmt.Errorf("the script cannot load modules")
		},
	}
	thread.SetMaxExecutionSteps(uint64(limits.ExecSteps))

	// The run's context bounds the script: a timeout, an interrupt and
	// the session's own cancellation all land as a thread cancel. The
	// watcher lives only as long as the run context does, and the run
	// cancels that before it returns.
	runCtx, cancel := context.WithTimeout(ctx, time.Duration(limits.TimeoutS)*time.Second)
	defer cancel()
	st.ctx = runCtx
	go func() {
		<-runCtx.Done()
		thread.Cancel("codemode: the run's time is up or the run was interrupted")
	}()

	value, err := st.exec(thread, opts.Script, opts.Args, opts.Input, 0)
	result := codemode.RunResult{
		Output:         st.output.Lines,
		Truncated:      st.output.Truncated,
		Value:          value,
		Calls:          st.calls,
		FailedCalls:    st.feedback.Count,
		FailureSamples: st.feedback.Samples,
		ScriptDeps:     st.scripts.Deps,
	}
	if err != nil {
		return result, fmt.Errorf("the script failed: %w", err)
	}
	result.StoreWrites = st.store.Writes()
	return result, nil
}

func (st *state) exec(thread *starlark.Thread, source string, args, input json.RawMessage, depth int) (json.RawMessage, error) {
	argsValue, err := starlarkFromJSON(thread, args)
	if err != nil {
		return nil, err
	}
	inputValue, err := starlarkFromJSON(thread, input)
	if err != nil {
		return nil, err
	}
	predeclared := starlark.StringDict{
		"call_script": st.callScriptBuiltin(depth),
		"call":        starlark.NewBuiltin("call", st.callBuiltin),
		"gather":      starlark.NewBuiltin("gather", st.gatherBuiltin),
		"exit":        starlark.NewBuiltin("exit", st.exitBuiltin),
		"store_value": starlark.NewBuiltin("store_value", st.storeBuiltin),
		"load_value":  starlark.NewBuiltin("load_value", st.loadBuiltin),
		// The json module is pure and deterministic, so a script can
		// decode a result's structured payload with json.decode.
		"json":  jsonmod.Module,
		"args":  argsValue,
		"input": inputValue,
	}
	// The options are explicit, not syntax.LegacyFileOptions: a script's
	// powers must not follow the process-global resolver flags a host may
	// set. A script is top-level code, so it may loop, branch and
	// reassign there, and `while` is allowed: the step budget and the
	// timeout bound every loop. Recursion stays off.
	fileOpts := &syntax.FileOptions{
		Set:             true,
		While:           true,
		TopLevelControl: true,
		GlobalReassign:  true,
	}
	_, err = starlark.ExecFileOptions(fileOpts, thread, "script.star", source, predeclared)
	var ex *scriptExit
	if errors.As(err, &ex) {
		return ex.value, nil
	}
	return nil, err
}

func (st *state) callScriptBuiltin(depth int) *starlark.Builtin {
	return starlark.NewBuiltin("call_script", func(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var name string
		var arg, input starlark.Value = starlark.None, starlark.None
		if err := starlark.UnpackArgs(b.Name(), args, kwargs, "name", &name, "args?", &arg, "input?", &input); err != nil {
			return nil, err
		}
		if name == "" {
			return nil, fmt.Errorf("a saved script needs a non-empty string name")
		}
		if max := st.scripts.Limits.MaxScriptDepth; depth >= max {
			return nil, fmt.Errorf("saved script depth exceeds tools.codemode.max_script_depth (%d)", max)
		}
		a, err := marshal(thread, arg)
		if err != nil {
			return nil, err
		}
		i, err := marshal(thread, input)
		if err != nil {
			return nil, err
		}
		source, err := st.scripts.Resolve(st.ctx, name)
		if err != nil {
			return nil, err
		}
		value, err := st.exec(thread, source, a, i, depth+1)
		if err != nil {
			return nil, err
		}
		if len(value) > 1048576 {
			return nil, fmt.Errorf("codemode: the return value is over 1048576 bytes; print a summary instead")
		}
		return starlarkFromJSON(thread, value)
	})
}

// starlarkFromJSON converts a JSON value to Starlark; absent input is None.
func starlarkFromJSON(thread *starlark.Thread, raw json.RawMessage) (starlark.Value, error) {
	if len(raw) == 0 {
		return starlark.None, nil
	}
	out, err := starlark.Call(thread, jsonmod.Module.Members["decode"], starlark.Tuple{starlark.String(raw)}, nil)
	if err != nil {
		return nil, fmt.Errorf("decoding the script's JSON input: %w", err)
	}
	return out, nil
}

// callBuiltin runs one tool call: `call("read", {"path": "..."})`.
//
// A refusal, a failure and a cancellation come back as data in the
// result; only a call that could not be made at all is a Starlark
// error.
func (st *state) callBuiltin(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var name string
	var value starlark.Value = starlark.None
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "name", &name, "args?", &value); err != nil {
		return nil, err
	}
	return st.call(thread, name, value)
}

// call makes one nested call and shapes its result.
func (st *state) call(thread *starlark.Thread, name string, value starlark.Value) (starlark.Value, error) {
	raw, err := marshal(thread, value)
	if err != nil {
		return nil, err
	}
	results, err := st.nested.Call(st.ctx, []core.NestedCall{{Tool: name, Arguments: raw}})
	if err != nil {
		return nil, err
	}
	if len(results) != 1 {
		return nil, fmt.Errorf("the %s call came back with %d results", name, len(results))
	}
	st.calls++
	return nestedToStarlark(thread, results[0], st.feedback.Record(results[0])), nil
}

// gatherBuiltin fans out: `gather([("read", {...}), ("grep", {...})])`.
//
// The whole list is one batch, and the results come back in the order
// the list names them. The seam decides how the batch runs: the calls
// that only read run at the same time, and the rest run in order. The
// arguments are marshalled before the batch starts, on the
// interpreter's own goroutine: a Starlark thread is not safe for
// concurrent use, so nothing after this point touches it.
func (st *state) gatherBuiltin(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var list *starlark.List
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "calls", &list); err != nil {
		return nil, err
	}
	if list.Len() == 0 {
		return starlark.NewList([]starlark.Value{}), nil
	}
	if list.Len() > MaxGatherWidth {
		return nil, fmt.Errorf("gather takes at most %d calls, got %d", MaxGatherWidth, list.Len())
	}
	calls := make([]core.NestedCall, list.Len())
	for i := 0; i < list.Len(); i++ {
		entry := list.Index(i)
		tuple, ok := entry.(starlark.Tuple)
		if !ok || tuple.Len() != 2 {
			return nil, fmt.Errorf("gather entry %d is not a (name, args) pair", i)
		}
		name, ok := starlark.AsString(tuple.Index(0))
		if !ok {
			return nil, fmt.Errorf("gather entry %d's name is not a string", i)
		}
		raw, err := marshal(thread, tuple.Index(1))
		if err != nil {
			return nil, fmt.Errorf("gather entry %d: %w", i, err)
		}
		calls[i] = core.NestedCall{Tool: name, Arguments: raw}
	}
	results, err := st.nested.Call(st.ctx, calls)
	if err != nil {
		return nil, fmt.Errorf("gather: %w", err)
	}
	if len(results) != len(calls) {
		return nil, fmt.Errorf("gather asked for %d calls and came back with %d results", len(calls), len(results))
	}
	st.calls += len(results)
	values := make([]starlark.Value, len(results))
	for i, res := range results {
		values[i] = nestedToStarlark(thread, res, st.feedback.Record(res))
	}
	return starlark.NewList(values), nil
}

// exitBuiltin ends the script: `exit({"answer": 42})`.
func (st *state) exitBuiltin(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var value starlark.Value = starlark.None
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "value?", &value); err != nil {
		return nil, err
	}
	if value != starlark.None {
		raw, err := marshal(thread, value)
		if err != nil {
			return nil, err
		}
		return nil, &scriptExit{value: raw}
	}
	return nil, &scriptExit{}
}

// loadBuiltin reads one value from the session's codemode store:
// `load_value("cursor")`.
func (st *state) loadBuiltin(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var key string
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "key", &key); err != nil {
		return nil, err
	}
	value, ok, err := st.store.Load(key)
	if err != nil {
		return nil, err
	}
	if !ok {
		return starlark.None, nil
	}
	return starlarkFromJSON(thread, value)
}

// storeBuiltin writes one JSON value to the session's codemode store:
// `store_value("cursor", 3)`. Storing None deletes the key.
func (st *state) storeBuiltin(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var key string
	var value starlark.Value = starlark.None
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "key", &key, "value?", &value); err != nil {
		return nil, err
	}
	if value == starlark.None {
		if err := st.store.Delete(key); err != nil {
			return nil, err
		}
		return starlark.None, nil
	}
	raw, err := marshal(thread, value)
	if err != nil {
		return nil, fmt.Errorf("the store value: %w", err)
	}
	if err := st.store.Set(key, raw); err != nil {
		return nil, err
	}
	return starlark.None, nil
}

// marshal turns a Starlark value into JSON.
func marshal(thread *starlark.Thread, value starlark.Value) (json.RawMessage, error) {
	out, err := starlark.Call(thread, jsonmod.Module.Members["encode"], starlark.Tuple{value}, nil)
	if err != nil {
		return nil, fmt.Errorf("the call's arguments: %w", err)
	}
	return json.RawMessage(string(out.(starlark.String))), nil
}

// nestedToStarlark shapes a nested result for the script.
//
// The structured payload becomes a dict when it is a JSON object and a
// string otherwise, so a script reads fields directly and falls back to
// json.decode for arrays and scalars. The engine does not make a second
// schema round trip.
func nestedToStarlark(thread *starlark.Thread, res core.NestedResult, ok bool) starlark.Value {
	dict := starlark.NewDict(7)
	_ = dict.SetKey(starlark.String("ok"), starlark.Bool(ok))
	_ = dict.SetKey(starlark.String("handle"), starlark.String(res.Handle))
	_ = dict.SetKey(starlark.String("tool"), starlark.String(res.Tool))
	_ = dict.SetKey(starlark.String("outcome"), starlark.String(string(res.Outcome)))
	_ = dict.SetKey(starlark.String("text"), starlark.String(res.Text))
	_ = dict.SetKey(starlark.String("is_error"), starlark.Bool(res.IsError))
	if res.Structured == nil {
		_ = dict.SetKey(starlark.String("structured"), starlark.None)
		return dict
	}
	if trimmed := bytes.TrimLeft(res.Structured, " \t\n\r"); len(trimmed) > 0 && trimmed[0] == '{' {
		decoded, err := starlark.Call(thread, jsonmod.Module.Members["decode"], starlark.Tuple{starlark.String(trimmed)}, nil)
		if err == nil {
			_ = dict.SetKey(starlark.String("structured"), decoded)
			return dict
		}
	}
	_ = dict.SetKey(starlark.String("structured"), starlark.String(res.Structured))
	return dict
}
