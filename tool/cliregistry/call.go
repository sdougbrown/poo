package cliregistry

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	registry "github.com/sdougbrown/cli-registry"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/core/prompt"
	"github.com/sdougbrown/poo/ext/cli"
	"github.com/sdougbrown/poo/internal/caps"
	"github.com/sdougbrown/poo/internal/jsonutil"
	"github.com/sdougbrown/poo/internal/schematext"
	"github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/tool/bash"
)

// CallTool runs one registered tool.
//
// The call is side-effecting: an arbitrary command can change anything,
// so the permission policy decides about it the way it decides about
// bash.
type CallTool struct {
	// catalog is the set of tools the call may run.
	catalog *Catalog
	// search reports that the session offers find_tool over the
	// catalog, so an unknown name can point at the search.
	search bool
	// sessionTools are the names of the tools the session offers. A
	// refusal that says "call it directly" is only true for a name
	// this list holds; nil keeps the binary-scoped refusal for a tool
	// built without the session's names.
	sessionTools []string
	// executor runs the tool. Nil means the local executor, the way it
	// does for bash.
	executor exec.Executor
}

// NewCall returns the tool that runs a catalog entry.
func NewCall(catalog *Catalog) *CallTool {
	return &CallTool{catalog: catalog}
}

// LocalWorkspaceSurface reports that a CLI registry call runs a local
// process in the session's working directory and has no remote workspace
// transport.
func (*CallTool) LocalWorkspaceSurface() string { return "the CLI registry" }

// WithExecutor gives the tool the executor its commands run through.
//
// It is the executor bash uses, so a registered tool runs in the same
// place and under the same process rules as a shell command.
func (t *CallTool) WithExecutor(e exec.Executor) *CallTool {
	t.executor = e
	return t
}

// WithSearch says whether the session offers a search over the catalog.
//
// The hint an unknown name gets depends on it: a session that cannot
// search is not pointed at a search.
func (t *CallTool) WithSearch(search bool) *CallTool {
	t.search = search
	return t
}

// WithSessionTools gives the tool the names of the tools the session
// offers beside it.
//
// The built-in refusal tells the model to call a tool directly, which
// only works when the session offers it: a name the settings disabled,
// or one a profile did not include, gets the catalog's hint instead.
func (t *CallTool) WithSessionTools(names []string) *CallTool {
	t.sessionTools = names
	return t
}

// callDescription is what the tool says it is for.
//
// The name alone read as a dispatcher, so the description says what the call
// cannot do: a tool the session offers beside it, the call itself, and a
// shell are all called directly, never through it.
const callDescription = CallToolName + " runs one of the commands registered in the catalog, and only those. " +
	"It is not a general dispatcher: the tools this session offers beside it are called directly, and " +
	CallToolName + " cannot run them, itself, a shell, or anything the catalog does not list."

// CanBackgroundRunningCall reports that a call's running command can
// finish under a job without restarting: the process runs detached from
// the run, the way a bash command does.
func (*CallTool) CanBackgroundRunningCall() bool { return true }

// Spec describes the tool.
func (t *CallTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name:        CallToolName,
		Description: callDescription,
		Schema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "` + CommandArgument + `": {"type": "string", "description": "One line of the catalog: the registered command's name."},
    "args": {"type": "object", "additionalProperties": true, "description": "The command's arguments, as the catalog line describes them."}
  },
  "required": ["` + CommandArgument + `"]
,"additionalProperties":false}`),
		Class:      core.ClassSideEffecting,
		PrimaryArg: CommandArgument,
		// A registered tool runs where bash runs, so it leaves the turn
		// the same way. Background true turns the call into a job, and
		// the result arrives as a message.
		Background: core.BackgroundAllowed,
	}
}

// The prompt section the tool brings.
//
// The catalog has a section of its own, which the session renders; the
// tool adds what the catalog cannot say: what a call does when it fails,
// and where its output goes.
//
//go:embed call.md
var callSectionText string

var callSection = prompt.MustCompile(CallToolName, callSectionText, nil)

// PromptSection renders the tool's guidance.
func (t *CallTool) PromptSection(env prompt.Env) string { return callSection.Render(env) }

// callArgs are the tool's arguments.
type callArgs struct {
	// Command is the registered command to run.
	Command string `json:"command"`
	// Args are the command's arguments, as a JSON object.
	Args json.RawMessage `json:"args,omitempty"`
}

// builtinToolNames are the tools poo offers beside the catalog.
//
// A model that read the catalog's tool as a dispatcher reached for it with
// one of these, so the refusal names the mistake rather than the catalog's
// size. cmd/poo's test pins the list to the tools the binary builds.
var builtinToolNames = []string{
	"bash", "read", "grep", "codegraph", "history", "edit", "write", "patch", "fetch", "codemode",
	"jobs", "find_tool", cli.CallMCPToolName, "feeds", "finish",
}

// preparedCall is a validated call_cli call.
type preparedCall struct {
	requireJSON bool
	// command is the registered command.
	command string
	// args are the command's arguments.
	args map[string]any
	// plan is the command the call runs.
	plan *registry.Plan
	// key is the call's canonical input.
	key json.RawMessage
}

// Summary describes the call for a human reader.
func (p *preparedCall) Summary() string {
	return strings.TrimSpace(p.command + " " + string(jsonutil.Marshal(p.args)))
}

// CanonicalKey returns the call's prepared input.
func (p *preparedCall) CanonicalKey() json.RawMessage { return p.key }

// EvidenceArguments returns the arguments a decision model may see.
func (p *preparedCall) EvidenceArguments() json.RawMessage { return p.key }

// Prepare validates the arguments and plans the command.
//
// The command has to be in the catalog, and the arguments have to fit the
// command's schema, including the library's rule about a value a
// separate-value binding would put where the command parses options.
// Both are refused here, before a process exists, so a malformed call
// never reaches a command and the model sees the reason instead of the
// command's failure. The plan is the command and nothing else: no
// environment is read and no process is started until Call.
func (t *CallTool) Prepare(raw json.RawMessage, env core.PrepareEnv) (core.Prepared, error) {
	if t.catalog == nil {
		return nil, core.InvalidArgsf("%s: no CLI registry is configured", CallToolName)
	}
	var a callArgs
	if err := jsonutil.DecodeStrict(raw, &a); err != nil {
		return nil, core.InvalidArgsf("%s: %v", CallToolName, err)
	}
	entry, ok := t.catalog.Lookup(a.Command)
	if !ok {
		return nil, t.unknownCommand(a.Command)
	}
	args := map[string]any{}
	if len(a.Args) > 0 {
		// An omitted args is an empty object, because a command that takes
		// no arguments is called with the command alone. An explicit null
		// is not the same thing: the property's type is an object.
		if string(a.Args) == "null" {
			return nil, core.InvalidArgsf("%s: %s: args must be an object, not null", CallToolName, a.Command)
		}
		if err := json.Unmarshal(a.Args, &args); err != nil {
			return nil, core.InvalidArgsf("%s: %s: args must be an object: %v", CallToolName, a.Command, err)
		}
	}
	plan, err := t.catalog.Plan(a.Command, args)
	if err != nil {
		return nil, planError(CallToolName, a.Command, entry.Schema, err)
	}
	key := jsonutil.Marshal(struct {
		Command string         `json:"command"`
		Args    map[string]any `json:"args"`
	}{a.Command, args})
	return &preparedCall{command: a.Command, args: args, plan: plan, key: key}, nil
}

// unknownCommand answers a command the catalog does not hold.
//
// Two misreadings cost a model a round trip each, so they are answered
// with the correction: call_cli nested inside itself, and a tool the
// session offers directly passed to call_cli as if it were registered.
// Everything else is told what the catalog does hold, as far as the
// prompt lists it.
func (t *CallTool) unknownCommand(command string) error {
	switch {
	case command == CallToolName || command == "call_tool":
		return core.InvalidArgsf("%s: %q is this tool; pass a registered command's name as \"command\", "+
			"not %s itself", CallToolName, command, CallToolName)
	case t.isRefusableBuiltin(command):
		return core.InvalidArgsf("%s: %q is a built-in tool; call it directly instead of through %s",
			CallToolName, command, CallToolName)
	}
	if t.catalog.Len() == 0 {
		return core.InvalidArgsf("%s: no tool is registered", CallToolName)
	}
	return core.InvalidArgsf("%s: no tool named %q; %s",
		CallToolName, command, t.catalog.NamesHint(t.search))
}

// isRefusableBuiltin reports whether the refusal may name the command
// a built-in tool: the command is one of the binary's tools, and the
// session offers it too.
func (t *CallTool) isRefusableBuiltin(command string) bool {
	if !slices.Contains(builtinToolNames, command) {
		return false
	}
	return t.sessionTools == nil || slices.Contains(t.sessionTools, command)
}

// planError reports a call the tool's own definition refused.
//
// A validation failure is the model's to correct, so it comes back as
// an invalid call: the schema, and a value a separate-value binding
// would put where the command reads an option, are both the library's
// checks and both land here. Anything else is the manifest being
// unusable — a binding that cannot be built, or a working directory that
// does not resolve — and it is reported as it is. tool is the tool over the
// catalog, and name the entry whose schema refused the arguments; a direct
// tool is named after its entry, so it names it once.
func planError(tool, name string, schema map[string]any, err error) error {
	var invalid *registry.ValidationError
	if errors.As(err, &invalid) {
		// The refusal is the model's to correct, so it renders in the
		// schema's own vocabulary: the shared renderer, aimed at the
		// tool's schema.
		return core.InvalidArgsf("%s: %s", subject(tool, name), schematext.IssuesText(name, schema, invalid.Issues))
	}
	return fmt.Errorf("%s: %w", subject(tool, name), err)
}

// Call runs the planned command through the session's executor.
func (t *CallTool) Call(ctx context.Context, in core.Prepared, env core.ToolEnv) (core.ToolResult, error) {
	return runCall(ctx, CallToolName, t.executor, in, env)
}

// CallJSON requires a decoded value instead of an exit envelope.
func (t *CallTool) CallJSON(ctx context.Context, in core.Prepared, env core.ToolEnv) (core.ToolResult, error) {
	if p, ok := in.(*preparedCall); ok {
		copy := *p
		copy.requireJSON = true
		in = &copy
	}
	return t.Call(ctx, in, env)
}

// runCall runs a prepared value the tool named tool made.
//
// Both tools over the catalog run their plan through the same runner, so an
// entry offered directly runs exactly as the call over the catalog runs it,
// and neither can drift from the other. The tool's name is the prefix a
// failure carries: a call names itself and the command it runs, and a direct
// tool is already named after its command.
func runCall(ctx context.Context, tool string, executor exec.Executor, in core.Prepared, env core.ToolEnv) (core.ToolResult, error) {
	p, ok := in.(*preparedCall)
	if !ok {
		return core.ToolResult{}, fmt.Errorf("%s: prepared value is not a %s call", tool, tool)
	}
	if p.plan == nil {
		return core.ToolResult{}, fmt.Errorf("%s: the call has no plan", subject(tool, p.command))
	}
	return runner{executor: executor}.run(ctx, tool, p, env)
}

// subject names what a failure is about.
//
// A call is the tool and the command inside it; a direct tool is the command
// alone, so it says its name once.
func subject(tool, command string) string {
	if tool == command {
		return tool
	}
	return tool + ": " + command
}

// runner runs a planned command through a session's executor.
type runner struct {
	// executor runs the command. Nil means the local executor, the way it
	// does for bash.
	executor exec.Executor
}

// run runs one planned command.
//
// The command runs where bash runs and under the same rules: the
// session's executor (the sandbox, when the settings name one), the
// session's working directory unless the manifest fixes one, an
// environment looked up in the session's scrubbed one with a manifest's
// session:id resolving to the session's own ID, and the run's
// context, so a cancelled run stops the tool and everything it started.
//
// The output is the tool's stdout and stderr with its exit status, in the
// envelope bash's observation uses. An exit outside the tool's success
// codes and a timeout are recoverable failures: the model sees what the
// command said and may try something else.
func (r runner) run(ctx context.Context, tool string, p *preparedCall, env core.ToolEnv) (core.ToolResult, error) {
	// A manifest's env:NAME is resolved against the session's scrubbed
	// environment, never the host's: a name the scrub removed or the
	// passthrough list left out is a reference the tool cannot have. A
	// manifest's session:id resolves to this call's session, at the
	// call, never when the settings loaded.
	environ, err := p.plan.ResolveEnvScoped(exec.Lookup(env.Env), exec.SessionScope(env.SessionID))
	if err != nil {
		return core.ToolResult{}, fmt.Errorf("%s: %w", subject(tool, p.command), err)
	}

	dir := p.plan.Dir
	if dir == "" {
		dir = env.WorkingDir
	}

	cap := env.Settings.ObservationCapChars
	if cap <= 0 {
		cap = caps.ObservationMax
	}

	// A context that has already ended runs nothing: starting the
	// command only for the executor to stop it gives a fast command
	// time for its side effects. The call is classified the way a
	// stopped one is.
	if res, ok := stoppedResult(ctx, 0, registry.Output{}, cap, streamTails{}); ok {
		return res, nil
	}

	executor := r.executor
	if executor == nil {
		executor = bash.NewLocal()
	}

	runCtx := ctx
	if p.plan.Timeout > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, p.plan.Timeout)
		defer cancel()
	}

	stdout := bash.NewCappedBuffer(bash.CaptureCap)
	stderr := bash.NewCappedBuffer(bash.CaptureCap)
	if env.SetInspect != nil {
		env.SetInspect("", bash.InspectStreams(stdout, stderr))
	}
	if env.SetProgress != nil {
		// Progress reads both streams live: the receipt a promoted call
		// gets should show what the command wrote, not the fact that its
		// output was split in two buffers.
		env.SetProgress(func() string {
			out, diag := stdout.String(), stderr.String()
			switch {
			case out == "":
				return diag
			case diag == "":
				return out
			default:
				return out + "\n" + diag
			}
		})
	}

	start := time.Now()
	proc, err := executor.Start(runCtx, exec.Command{
		Argv:   p.plan.Argv,
		Dir:    dir,
		Env:    environ,
		Stdin:  p.plan.Stdin,
		Stderr: stderr,
	}, stdout)
	if err != nil {
		return core.ToolResult{}, fmt.Errorf("%s: %w", subject(tool, p.command), err)
	}
	code, waitErr := proc.Wait()

	var signal string
	tails := streamTails{
		stdout:      stdout.Tail(),
		stderr:      stderr.Tail(),
		stdoutTotal: stdout.TotalRunes(),
		stderrTotal: stderr.TotalRunes(),
	}
	out := registry.Output{
		Stdout:    []byte(stdout.String()),
		Stderr:    []byte(stderr.String()),
		Truncated: stdout.Truncated() || stderr.Truncated(),
		ExitCode:  code,
		Duration:  time.Since(start),
	}

	// A command the executor stopped was stopped by the run's context,
	// so what it wrote before is all there is. A command that exited on
	// its own keeps its own outcome, however long the teardown of what
	// it left behind takes.
	if proc.Stopped() {
		timeout := bash.StopTimeout(ctx, p.plan.Timeout, start, out.Duration, errors.Is(context.Cause(runCtx), context.DeadlineExceeded))
		if res, ok := stoppedResult(runCtx, timeout, out, cap, tails); ok {
			return res, nil
		}
	}

	// A command that died by a signal on its own has no exit status. The
	// failure envelope names the signal, the way bash's does; a command
	// the run's context stopped reports the timeout or the cancellation
	// instead.
	if !proc.Stopped() && code < 0 {
		if sp, ok := proc.(exec.SignaledProcess); ok {
			signal = sp.Signal()
		}
	}

	// A failed tool's exit and diagnostics take precedence over an incomplete write.
	res, err := p.plan.Finish(out)
	if err != nil {
		return failed(tool, err, cap, signal, tails)
	}
	if errors.Is(waitErr, exec.ErrStdinIncomplete) {
		return core.ToolResult{}, fmt.Errorf("%s: %w", subject(tool, p.command), exec.ErrStdinIncomplete)
	}
	// A tool whose manifest decodes JSON returns that JSON as the
	// result: the decoded value is the output, and the bash
	// exit-code envelope is bypassed. Two edges fall through to the
	// envelope (both pinned): a decoded null, and a decoded result
	// whose marshalled form is longer than the observation cap,
	// counted in characters the way the cap is sized. A successful
	// call's stderr is diagnostics the model still needs, so it rides
	// on the decoded text after a newline, and a cut capture says so
	// the way the envelope does.
	if res.Decoded != nil {
		// The encoder keeps the bytes a Marshal would HTML-escape, so
		// a value that holds & or < comes back as the tool printed
		// it; it sorts map keys the way Marshal does.
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(res.Decoded); err != nil {
			return failed(tool, err, cap, "", tails)
		}
		// The encoder appends a newline; drop it.
		buf.Truncate(buf.Len() - 1)
		raw := buf.Bytes()
		if caps.RuneCount(string(raw)) <= cap {
			return core.ToolResult{Text: decodedText(string(raw), res.Stderr, res.Truncated, tails, cap), Structured: raw}, nil
		}
		// An over-budget decoded result falls through to the envelope
		// below, which elides the middle and keeps the exit code.
	}
	if p.requireJSON {
		return core.ToolResult{}, fmt.Errorf("%s: no decoded JSON within the observation limit", tool)
	}
	returncode := res.ExitCode
	text, structured := bash.Envelope(bash.Observation{
		ExitCode:         &returncode,
		Output:           string(res.Stdout),
		Stderr:           string(res.Stderr),
		Cap:              cap,
		Truncated:        res.Truncated,
		OutputTail:       tails.stdout,
		TotalChars:       tails.stdoutTotal,
		StderrTail:       tails.stderr,
		StderrTotalChars: tails.stderrTotal,
	})
	return core.ToolResult{Text: text, Structured: structured}, nil
}

// streamTails carries the rolling suffixes and total character counts of
// the two captured streams from their buffers to the observation. They
// are disjoint from the captured prefixes and are only reported when a
// stream overflowed the capture limit.
type streamTails struct {
	stdout, stderr           string
	stdoutTotal, stderrTotal int
}

// decodedText renders a decoded JSON result with any stderr diagnostics
// and rolling tails, all within cap characters. The decoded JSON is kept
// whole; the truncation note, the stderr prefix, and any kept tail share
// the room the cap leaves after it. When a rolling tail exists, half the
// remaining room is reserved for tails so a large captured stderr prefix
// cannot hide the command's actual end.
func decodedText(raw string, stderr []byte, truncated bool, tails streamTails, cap int) string {
	text := raw
	remaining := cap - caps.RuneCount(text)

	note := ""
	cutNote := ""
	if truncated {
		note = "\ntruncated: " + decodedTruncationHint(tails, 1)
		cutNote = "\ntruncated: " + decodedTruncationHint(tails, 0)
		reserve := note
		if caps.RuneCount(cutNote) > caps.RuneCount(reserve) {
			reserve = cutNote
		}
		remaining -= caps.RuneCount(reserve)
	}
	tailBudget := 0
	if truncated && (tails.stdout != "" || tails.stderr != "") && remaining > 0 {
		tailBudget = remaining / 2
		if max := 2 * bash.CaptureTailCap; tailBudget > max {
			tailBudget = max
		}
	}
	if len(stderr) > 0 {
		stderrText := string(stderr)
		room := remaining - tailBudget - 1 // the leading newline
		stderrRunes := caps.RuneCount(stderrText)
		switch {
		case room <= 0:
		case stderrRunes <= room:
			add := "\n" + stderrText
			text += add
			remaining -= caps.RuneCount(add)
		default:
			const marker = "\n… stderr elided …"
			if markerRunes := caps.RuneCount(marker); room >= markerRunes {
				add := "\n" + caps.RunePrefix(stderrText, room-markerRunes) + marker
				text += add
				remaining -= caps.RuneCount(add)
			}
		}
	}
	if !truncated {
		return text
	}
	before := caps.RuneCount(text)
	appended := false
	if tailBudget > 0 {
		text, appended = appendDecodedTails(text, tails, tailBudget)
		remaining -= caps.RuneCount(text) - before
	}
	if remaining <= 0 {
		note = cutNote
	}
	if !appended {
		// No elision marker or tail was appended, so the tail hint's
		// marker claim would be false.
		note = "\ntruncated: " + bash.TruncationHint
	}
	return text + note
}

// appendDecodedTails appends any rolling suffix the capture kept after
// an elision marker, within the remaining character budget, so a decoded
// JSON result whose other stream overflowed still shows the command's
// actual end without growing past the observation cap. It returns the
// text extended and reports how many characters of each suffix fit.
func appendDecodedTails(text string, tails streamTails, remaining int) (string, bool) {
	appended := false
	if tails.stdout != "" {
		const marker = "\n… output elided …\n"
		if budget := remaining - caps.RuneCount(marker); budget > 0 {
			keep := caps.RuneSuffix(tails.stdout, budget)
			text += marker + keep
			remaining -= caps.RuneCount(marker) + caps.RuneCount(keep)
			appended = true
		}
	}
	if tails.stderr != "" {
		const marker = "\n… stderr elided …\n"
		if budget := remaining - caps.RuneCount(marker); budget > 0 {
			keep := caps.RuneSuffix(tails.stderr, budget)
			text += marker + keep
			remaining -= caps.RuneCount(marker) + caps.RuneCount(keep)
			appended = true
		}
	}
	return text, appended
}

// decodedTruncationHint names which captured stream overflowed when a
// decoded JSON result still fits the observation cap. The kept suffix is
// appended as text by appendDecodedTails, not as an envelope field, so
// the hint describes what the text shows. remaining is the budget left
// after the text, reported when it is zero so the model knows a suffix
// was cut short by the observation cap.
func decodedTruncationHint(tails streamTails, remaining int) string {
	base := ""
	switch {
	case tails.stdout != "" && tails.stderr != "":
		base = fmt.Sprintf("Output and stderr passed the capture limit of %d bytes. Their middles were dropped and up to %d bytes from each stream's actual end follow the elision markers.", bash.CaptureCap, bash.CaptureTailCap)
	case tails.stdout != "":
		base = fmt.Sprintf("Output passed the capture limit of %d bytes. The middle was dropped and up to %d bytes from stdout's actual end follow the elision marker.", bash.CaptureCap, bash.CaptureTailCap)
	case tails.stderr != "":
		base = fmt.Sprintf("Stderr passed the capture limit of %d bytes. The middle was dropped and up to %d bytes from stderr's actual end follow the elision marker.", bash.CaptureCap, bash.CaptureTailCap)
	default:
		base = bash.TruncationHint
	}
	if remaining <= 0 {
		return base + " The observation cap cut the kept suffix short; redirect to a file and inspect narrower ranges."
	}
	return base
}

// stoppedResult renders a call the run's context ended, and reports
// whether it did.
//
// Whatever the command wrote before it was stopped is kept: it is the
// output the model needs to see why the call did not finish. A deadline
// is a timeout; a cancellation is a failure without one.
func stoppedResult(ctx context.Context, timeout time.Duration, out registry.Output, cap int, tails streamTails) (core.ToolResult, bool) {
	switch {
	case errors.Is(context.Cause(ctx), context.DeadlineExceeded):
		text, structured := bash.Envelope(bash.Observation{
			TimedOut:         true,
			Timeout:          timeout,
			Output:           string(out.Stdout),
			Stderr:           string(out.Stderr),
			Cap:              cap,
			Truncated:        out.Truncated,
			OutputTail:       tails.stdout,
			TotalChars:       tails.stdoutTotal,
			StderrTail:       tails.stderr,
			StderrTotalChars: tails.stderrTotal,
		})
		return core.ToolResult{Text: text, Structured: structured, IsError: true}, true
	case errors.Is(ctx.Err(), context.Canceled):
		text, structured := bash.Envelope(bash.Observation{
			Output:           string(out.Stdout),
			Stderr:           string(out.Stderr),
			Cap:              cap,
			Truncated:        out.Truncated,
			OutputTail:       tails.stdout,
			TotalChars:       tails.stdoutTotal,
			StderrTail:       tails.stderr,
			StderrTotalChars: tails.stderrTotal,
		})
		return core.ToolResult{Text: text, Structured: structured, IsError: true}, true
	}
	return core.ToolResult{}, false
}

// failed renders a completed run outside the tool's success codes as an
// observation.
//
// Such a run is recoverable: the model sees what the command said, on
// both streams, and may try something else. Anything else is the
// environment being unusable, and it goes back as an error, named after the
// tool that ran it.
func failed(tool string, err error, cap int, signal string, tails streamTails) (core.ToolResult, error) {
	var exited *registry.ExecError
	if errors.As(err, &exited) {
		// A process that died by a signal has no exit status, so the
		// field is null, as it is in bash's envelope, and the signal the
		// envelope names is the one that killed it.
		var code *int
		if exited.ExitCode >= 0 {
			code = &exited.ExitCode
		}
		text, structured := bash.Envelope(bash.Observation{
			ExitCode:         code,
			Signal:           signal,
			Output:           string(exited.Stdout),
			Stderr:           string(exited.Stderr),
			Cap:              cap,
			Truncated:        exited.Truncated,
			OutputTail:       tails.stdout,
			TotalChars:       tails.stdoutTotal,
			StderrTail:       tails.stderr,
			StderrTotalChars: tails.stderrTotal,
		})
		return core.ToolResult{Text: text, Structured: structured, IsError: true}, nil
	}
	return core.ToolResult{}, fmt.Errorf("%s: %w", tool, err)
}
