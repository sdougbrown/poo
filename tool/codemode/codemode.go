// Package codemode implements the codemode tool: the model writes one
// script. The script's output, return value, and a summary of nested
// failures reach the model.
//
// The engine is the sandbox; the tool is the seam between the session
// and the engine. The script's calls go through the nested-call seam,
// so the permission engine judges every one of them.
package codemode

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/core/prompt"
	"github.com/sdougbrown/poo/ext/codemode"
	"github.com/sdougbrown/poo/internal/caps"
	"github.com/sdougbrown/poo/internal/jsonutil"
)

//go:embed prompt.md
var sectionText string

type promptData struct {
	Scripts bool
}

func promptSectionData(env prompt.Env) any {
	return promptData{Scripts: !env.ScriptsDisabled}
}

// section is the guidance the tool brings to the system prompt.
var section = prompt.MustCompile("codemode", sectionText, promptSectionData)

//go:embed quickjs.md
var quickJSSectionText string

var quickJSSection = prompt.MustCompile("codemode.quickjs", quickJSSectionText, promptSectionData)

// Tool is the codemode tool.
type Tool struct {
	// Engine runs the scripts. The engine names its script language, and
	// the guidance the tool renders follows it. A mismatched pairing
	// then cannot hand the model the wrong language's syntax.
	Engine codemode.Engine
	// Limits override the session's, for a binary that pins them.
	// Zero fields take the session's, or the engine's defaults.
	Limits codemode.Limits
}

// New returns a codemode tool that runs its scripts on the engine.
func New(engine codemode.Engine) *Tool {
	return &Tool{Engine: engine}
}

// languageEngine is an engine that names the script language it runs.
// An engine without the method gets the Starlark guidance, the language
// the seam's first engine runs.
type languageEngine interface {
	ScriptLanguage() string
}

// language is the script language of the tool's engine.
func (t *Tool) language() string {
	if lang, ok := t.Engine.(languageEngine); ok {
		return lang.ScriptLanguage()
	}
	return "starlark"
}

// Spec describes the tool.
func (t *Tool) Spec() core.ToolSpec {
	return t.SpecFor(core.SpecOptions{})
}

// SpecFor describes the tool adapted to the session's capabilities.
func (t *Tool) SpecFor(opts core.SpecOptions) core.ToolSpec {
	var script string
	if t.language() == "quickjs" {
		if opts.ScriptsDisabled {
			script = `"The body of an async JavaScript function for QuickJS. Call tools with await tools.<name>(args). Use load(key) and store(key, value) for JSON values kept across codemode calls. Use Promise.all for parallel reads. Use await parallel(() => [tools.x(args), ...]) to overlap independent writes. The callback must be synchronous and return each tool promise exactly once. Use .then(text) to show a tool result, text(string) to show selected text, or return a JSON value."`
		} else {
			script = `"The body of an async JavaScript function for QuickJS. Call tools with await tools.<name>(args) and saved codemode scripts with await scripts.call(name, args, input). Use load(key) and store(key, value) for JSON values kept across codemode calls. Use Promise.all for parallel reads. Use await parallel(() => [tools.x(args), ...]) to overlap independent writes. The callback must be synchronous and return each tool promise exactly once. Use .then(text) to show a tool result, text(string) to show selected text, or return a JSON value."`
		}
	} else {
		if opts.ScriptsDisabled {
			script = `"A Starlark script. It can call(name, args), gather([(name, args), ...]), load_value(key), store_value(key, value), print(x) and exit(value)."`
		} else {
			script = `"A Starlark script. It can call(name, args), gather([(name, args), ...]), call_script(name, args, input), load_value(key), store_value(key, value), print(x) and exit(value)."`
		}
	}
	savedProp := "\n    \"saved\": {\"type\": \"string\", \"description\": \"The name of a saved codemode script to run instead of an inline script. Supply either script or saved, not both.\"},"
	argsDesc := `"Optional object the script reads as args. Inline and saved calls share the same inputs."`
	inputDesc := `"Optional object the script reads as input. Inline and saved calls share the same inputs."`
	if opts.ScriptsDisabled {
		savedProp = ""
		argsDesc = `"Optional object the script reads as args."`
		inputDesc = `"Optional object the script reads as input."`
	}
	return core.ToolSpec{
		Name: "codemode",
		Description: "Run a short script whose only capability is calling your other tools. " +
			"Use it when one call's result decides the next call, or when many calls would flood the conversation: The script's output and a compact failure summary come back; intermediate tool results stay out of context.",
		Schema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "script": {"type": "string", "description": ` + script + `},` + savedProp + `
    "args": {"type": "object", "additionalProperties": true, "description": ` + argsDesc + `},
    "input": {"type": "object", "additionalProperties": true, "description": ` + inputDesc + `}
  }
,"additionalProperties":false}`),
		Class:      core.ClassSideEffecting,
		Background: core.BackgroundAllowed,
		PrimaryArg: "script",
	}
}

// args are the tool's arguments.
type args struct {
	Script string          `json:"script"`
	Saved  string          `json:"saved"`
	Args   json.RawMessage `json:"args"`
	Input  json.RawMessage `json:"input"`
}

// prepared is a validated script run.
type prepared struct {
	script string
	argVal json.RawMessage
	input  json.RawMessage
	ref    *core.ScriptRef
}

// ScriptUse names the saved definition the call resolved to.
func (p *prepared) ScriptUse() *core.ScriptRef { return p.ref }

// CanonicalKey returns the call's prepared input: the resolved script
// and its inputs, so the doom loop and duplicate-job keys match bash's.
func (p *prepared) CanonicalKey() json.RawMessage {
	key, _ := json.Marshal(struct {
		Script string          `json:"script"`
		Args   json.RawMessage `json:"args,omitempty"`
		Input  json.RawMessage `json:"input,omitempty"`
	}{p.script, p.argVal, p.input})
	return key
}

// ResolvedArguments returns the resolved script and its inputs.
func (p *prepared) ResolvedArguments() json.RawMessage {
	key, _ := json.Marshal(struct {
		Script string          `json:"script"`
		Args   json.RawMessage `json:"args,omitempty"`
		Input  json.RawMessage `json:"input,omitempty"`
	}{p.script, p.argVal, p.input})
	return key
}

// Summary describes the call for a human reader.
func (p *prepared) Summary() string {
	if p.ref != nil {
		return fmt.Sprintf("saved %s: %d bytes of script", p.ref.Name, len(p.script))
	}
	return fmt.Sprintf("%d bytes of script", len(p.script))
}

// Prepare decodes and validates the arguments. It has no side effects.
func (t *Tool) Prepare(raw json.RawMessage, env core.PrepareEnv) (core.Prepared, error) {
	var a args
	if err := jsonutil.DecodeStrict(raw, &a); err != nil {
		return nil, core.InvalidArgsf("the arguments: %v", err)
	}
	if (strings.TrimSpace(a.Script) == "") == (strings.TrimSpace(a.Saved) == "") {
		return nil, core.InvalidArgsf("supply exactly one of script or saved")
	}
	var ref *core.ScriptRef
	if a.Saved != "" {
		if env.Scripts == nil {
			return nil, core.InvalidArgsf("saved scripts are not available in this session")
		}
		def, err := env.Scripts.ResolveScript(core.ScriptEngineCodemode, a.Saved)
		if err != nil {
			return nil, core.InvalidArgsf("%v", err)
		}
		a.Script = def.Source
		ref = &core.ScriptRef{Name: def.Name, Engine: def.Engine, Revision: def.Revision, Sha256: def.Sha256}
	}
	if strings.TrimSpace(a.Script) == "" {
		return nil, core.InvalidArgsf("the script is empty")
	}
	return &prepared{script: a.Script, argVal: a.Args, input: a.Input, ref: ref}, nil
}

// Call runs the script on the engine.
//
// The script's tool calls go through the nested seam, so a refusal or a
// failure is data the script sees, and every call is recorded with the
// mode "nested" and this call's handle as its parent.
func (t *Tool) Call(ctx context.Context, in core.Prepared, env core.ToolEnv) (core.ToolResult, error) {
	if env.Nested == nil {
		return core.ToolResult{Text: t.noSeamText(), IsError: true}, nil
	}
	p := in.(*prepared)
	limits := t.Limits
	if limits.TimeoutS == 0 {
		limits.TimeoutS = env.Settings.CodemodeTimeoutS
	}
	if limits.ScriptMaxBytes == 0 {
		limits.ScriptMaxBytes = env.Settings.CodemodeScriptMaxBytes
	}
	if limits.MaxScriptDepth == 0 {
		limits.MaxScriptDepth = env.Settings.CodemodeMaxScriptDepth
	}
	if limits.MaxScriptCalls == 0 {
		limits.MaxScriptCalls = env.Settings.CodemodeMaxScriptCalls
	}
	if limits.OutputCapChars == 0 {
		limits.OutputCapChars = env.Settings.CodemodeOutputCapChars
	}
	if limits.ExecSteps == 0 {
		limits.ExecSteps = env.Settings.CodemodeExecSteps
	}

	var store map[string]json.RawMessage
	if env.CodemodeStore != nil {
		store = env.CodemodeStore.SnapshotStore()
	}
	result, err := t.Engine.Run(ctx, codemode.RunOptions{
		Script:  p.script,
		Args:    p.argVal,
		Input:   p.input,
		Nested:  env.Nested,
		Scripts: env.Scripts,
		Store:   store,
		Tools:   env.Tools,
		Limits:  limits,
	})
	if err == nil && env.CodemodeStore != nil && result.StoreWrites != nil && !result.StoreWrites.Empty() {
		if cerr := env.CodemodeStore.CommitStore(*result.StoreWrites); cerr != nil {
			if errors.Is(cerr, core.ErrSessionClosed) || errors.Is(cerr, core.ErrSessionBroken) {
				return core.ToolResult{}, cerr
			}
			err = fmt.Errorf("saving the codemode store: %w", cerr)
		}
	}
	text := resultText(result, err)
	cap := env.Settings.ObservationCapChars
	if cap <= 0 {
		cap = caps.ObservationMax
	}
	if utf8.RuneCountInString(text) > cap {
		text = caps.RunePrefix(text, cap) + "\n… the script's output was cut at the context budget"
	}
	return core.ToolResult{Text: text, IsError: err != nil, ScriptDeps: result.ScriptDeps}, nil
}

// noSeamText is what the model is told when the tool runs without a
// nested caller.
//
// A call the model makes has one, and so does a background job's call:
// the job owns its script's calls. The seam is missing only for a script
// that calls codemode itself, because the nesting is one call deep.
func (t *Tool) noSeamText() string {
	const prefix = "codemode runs only as a call the model makes: a script cannot run codemode itself"
	if t.language() == "quickjs" {
		return prefix + "; use await scripts.call(name, args, input) to run a saved codemode script"
	}
	return prefix + "; use call_script(name, args, input) to run a saved codemode script"
}

// resultText renders what the model sees of a script run: what the
// script did, then why it stopped, if it failed.
//
// A failed run keeps what it did. A script that timed out after an edit
// tells the model the edit happened, so the model does not issue it
// again.
func resultText(result codemode.RunResult, err error) string {
	var b strings.Builder
	fmt.Fprintf(&b, "the script made %d call(s)\n", result.Calls)
	if result.FailedCalls > 0 {
		label := "nested calls failed"
		if result.FailedCalls == 1 {
			label = "nested call failed"
		}
		fmt.Fprintf(&b, "%d %s: %s", result.FailedCalls, label, strings.Join(result.FailureSamples, "; "))
		if more := result.FailedCalls - len(result.FailureSamples); more > 0 {
			fmt.Fprintf(&b, "; +%d more", more)
		}
		b.WriteByte('\n')
	}
	for _, line := range result.Output {
		b.WriteString(line)
		b.WriteByte('\n')
	}
	if result.Truncated {
		b.WriteString("the printed output was cut at the output cap\n")
	}
	if result.Value != nil {
		b.WriteString("returned: ")
		b.WriteString(string(result.Value))
		b.WriteByte('\n')
	}
	if err != nil {
		b.WriteString(err.Error())
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n")
}

// PromptSection renders the tool's own section of the system prompt.
func (t *Tool) PromptSection(env prompt.Env) string {
	if t.language() == "quickjs" {
		return quickJSSection.Render(env)
	}
	return section.Render(env)
}
