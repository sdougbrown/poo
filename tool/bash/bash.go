// Package bash implements the bash tool: one command, one fresh shell.
//
// The tool is a thin, careful wrapper around bash. It runs the command
// in its own process group, captures the output into a capped buffer, kills
// whatever is left in the group when the call ends, and shows the model an
// observation that fits the context window.
package bash

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sdougbrown/poo/safety/exec"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/internal/caps"
	"github.com/sdougbrown/poo/internal/jsonutil"
)

// Defaults for the bash tool.
const (
	// DefaultTimeout is the per-call timeout when none is configured.
	DefaultTimeout = 120 * time.Second
	// MaxCallTimeout is the ceiling for a caller-supplied timeout.
	MaxCallTimeout = 10 * time.Minute
	// CaptureCap is the maximum captured prefix in bytes per stream.
	CaptureCap = 1 << 20
	// KillGrace is how long the process group gets between SIGTERM and
	// SIGKILL.
	KillGrace = 2 * time.Second
	// ObservationCapMax is the largest observation the model ever sees.
	ObservationCapMax = caps.ObservationMax
	// CharsPerToken is the plan's estimate of characters per token.
	CharsPerToken = core.CharsPerToken
	// ElisionHint tells the model how to see the elided middle.
	ElisionHint  = "Output too long. " + redirectHint
	redirectHint = "Redirect it to a file and inspect narrower ranges."
	// TimeoutHint tells the model how to handle a command that hit its timeout.
	TimeoutHint = "Command timed out. Re-run with \"background\": true for long work, or narrow the command."
)

// A nested call keeps all the capture holds only while the capture, in
// bytes, is no larger than the nested cap, in characters. The
// conversion does not compile when it is larger.
const _ = uint(core.NestedOutputCapChars - CaptureCap)

// TruncationHint tells the model how to see output past the capture
// buffer, when the observation cannot include the command's actual end.
var TruncationHint = fmt.Sprintf("Output passed the capture limit of %d bytes and the rest was dropped. "+redirectHint, CaptureCap)

// TimeoutHintNoBackground tells the model how to handle a command that hit
// its timeout when background jobs are disabled.
const TimeoutHintNoBackground = `Command timed out. Pass a larger "timeout" in milliseconds, or narrow the command.`

func timeoutHintFor(d time.Duration, noBackground bool) string {
	if d <= 0 {
		if noBackground {
			return TimeoutHintNoBackground
		}
		return TimeoutHint
	}
	duration := d.String()
	if d >= time.Minute && d%time.Second == 0 {
		duration = fmt.Sprintf("%dm%02ds", d/time.Minute, d%time.Minute/time.Second)
	}
	if noBackground {
		return fmt.Sprintf(`Command timed out after %s. Pass a larger "timeout" in milliseconds, or narrow the command.`, duration)
	}
	return fmt.Sprintf(`Command timed out after %s. Re-run with "background": true for long work, pass a larger "timeout" in milliseconds, or narrow the command.`, duration)
}

// RollingTailHint tells the model when output passed the capture limit
// and output_tail holds a rolling suffix from the command's actual end.
// tailBound is the character budget actually applied to output_tail in
// the observation, not the capture buffer's larger rolling-suffix cap.
func RollingTailHint(tailBound int) string {
	return fmt.Sprintf("Output passed the capture limit of %d bytes. Output_head is the captured prefix and output_tail is up to %d characters from the command's actual end; the middle was dropped. "+redirectHint, CaptureCap, tailBound)
}

// StderrRollingTailHint is RollingTailHint's stderr counterpart, used
// when only stderr carries a rolling suffix.
func StderrRollingTailHint(tailBound int) string {
	return fmt.Sprintf("Stderr passed the capture limit of %d bytes. Stderr_head is the captured prefix and stderr_tail is up to %d characters from the command's actual end; the middle was dropped. "+redirectHint, CaptureCap, tailBound)
}

// BothRollingTailHint tells the model when both streams passed the
// capture limit and carry disjoint rolling suffixes.
func BothRollingTailHint(outBound, errBound int) string {
	return fmt.Sprintf("Output passed the capture limit of %d bytes. Output_head and stderr_head are the captured prefixes; output_tail and stderr_tail are up to %d and %d characters from each stream's actual end. The middle was dropped. "+redirectHint, CaptureCap, outBound, errBound)
}

// ObservationCap returns the cap on the observation shown to the model.
//
// The cap is context-relative: min(30000, floor(0.06 × context_limit ×
// 3.5)) characters.
func ObservationCap(contextLimit int) int {
	return caps.Observation(contextLimit, CharsPerToken)
}

// The observation the model reads is an envelope.
//
// The output that fits under the cap is one field:
//
//	{"returncode": int|null, "timed_out": false, "output": "..."}
//
// The output that does not fit is elided, and the middle is dropped:
//
//	{"returncode": int|null, "timed_out": false, "output_head": "...",
//	 "output_tail": "...", "elided_chars": 1234, "hint": "..."}
//
// When output passed the capture buffer, output_head is the captured
// prefix and output_tail is a disjoint rolling suffix from the command's
// actual end, together with truncated=true and RollingTailHint.
//
// The cap and elided_chars are counted in characters, not bytes, and a
// cut never splits a rune. returncode is null when the process was
// killed, which is the case for a timeout. A timed-out call is a
// recoverable error, so the model is told the command failed.
const (
	// EnvelopeOutput is the field that holds the output that fits.
	EnvelopeOutput = "output"
	// EnvelopeOutputHead is the field that holds the head of an elided
	// output.
	EnvelopeOutputHead = "output_head"
	// EnvelopeOutputTail is the field that holds the tail of an elided
	// output.
	EnvelopeOutputTail = "output_tail"
	// EnvelopeStderr is the field that holds the error output that fits.
	EnvelopeStderr = "stderr"
	// EnvelopeStderrHead is the field that holds the head of an elided
	// error output.
	EnvelopeStderrHead = "stderr_head"
	// EnvelopeStderrTail is the field that holds the tail of an elided
	// error output.
	EnvelopeStderrTail = "stderr_tail"
	// EnvelopeOutputFile and EnvelopeStderrFile name complete raw streams.
	EnvelopeOutputFile = "output_file"
	EnvelopeStderrFile = "stderr_file"
	// EnvelopeElapsedSeconds reports the duration of slow commands.
	EnvelopeElapsedSeconds = "elapsed_s"
	// EnvelopeElidedChars is the field that holds the number of
	// characters dropped from the middle.
	EnvelopeElidedChars = "elided_chars"
	// EnvelopeReturncode is the field that holds the command's exit
	// status.
	EnvelopeReturncode = "returncode"
	// EnvelopeTimedOut is the field that holds the timeout flag.
	EnvelopeTimedOut = "timed_out"
	// EnvelopeSignal is the field that names the terminating signal when a
	// process dies by a signal on its own. It is omitted otherwise.
	EnvelopeSignal = "signal"
	// EnvelopeHint is the field that holds the hint about the elided
	// middle, or about the dropped end.
	EnvelopeHint = "hint"
	// EnvelopeTruncated is the field that says the capture buffer
	// dropped the end of the output. It is there only when it is true.
	EnvelopeTruncated = "truncated"
	// EnvelopeStdinIncomplete is the field that says the command exited
	// before reading all of the supplied input.
	EnvelopeStdinIncomplete = "stdin_incomplete"
)

// StdinIncompleteHint tells the model that the supplied input was not
// fully delivered to the command.
const StdinIncompleteHint = "The command exited before reading all of its stdin; its input was not fully delivered."

// Tool is the bash tool.
type Tool struct {
	// Timeout is the per-call timeout. Zero means DefaultTimeout.
	Timeout time.Duration
	// ObservationCap is the cap on the observation. Zero means the cap is
	// taken from the run's settings. A nonzero cap applies to a nested
	// call as well.
	ObservationCap int
	// Executor runs the command. Nil means the local executor.
	Executor exec.Executor
	// Scrub describes the environment the child gets.
	Scrub Scrub
	// spillMaxFiles and spillMaxBytes bound the kept spill files per
	// session. Zero uses the defaults.
	spillMaxFiles int
	spillMaxBytes int64
	// spills tracks the kept spill files by session.
	spills *spillTracker
}

// Option configures a bash tool.
type Option func(*Tool)

// WithExecutor gives the tool the executor its commands run through.
//
// The local executor runs the command in poo's own process space. A
// sandboxed executor runs it somewhere else, where the credentials the
// host tools use are not.
func WithExecutor(e exec.Executor) Option {
	return func(t *Tool) { t.Executor = e }
}

// WithScrub gives the tool the rules for the child environment.
func WithScrub(scrub Scrub) Option {
	return func(t *Tool) { t.Scrub = scrub }
}

// WithSpillBudget bounds the kept spill files per session, evicting the
// oldest files when either the file count or the total byte size would
// pass the bound. A nonpositive bound uses the default.
func WithSpillBudget(maxFiles int, maxBytes int64) Option {
	return func(t *Tool) {
		t.spillMaxFiles = maxFiles
		t.spillMaxBytes = maxBytes
	}
}

// New returns a bash tool.
func New(opts ...Option) *Tool {
	t := &Tool{}
	for _, opt := range opts {
		opt(t)
	}
	return t
}

// Snapshot returns a host-owned copy of the tool's configuration bound to
// executor. Later changes to the original tool's fields do not affect the
// copy, and the copy keeps its own spill state.
func (t *Tool) Snapshot(executor exec.Executor) *Tool {
	clone := &Tool{
		Timeout:        t.Timeout,
		ObservationCap: t.ObservationCap,
		Executor:       executor,
		Scrub:          cloneScrub(t.Scrub),
		spillMaxFiles:  t.spillMaxFiles,
		spillMaxBytes:  t.spillMaxBytes,
	}
	return clone
}

func cloneScrub(scrub Scrub) Scrub {
	clone := Scrub{
		Names:       append([]string(nil), scrub.Names...),
		Globs:       append([]string(nil), scrub.Globs...),
		Passthrough: append([]string(nil), scrub.Passthrough...),
		Deny:        append([]string(nil), scrub.Deny...),
	}
	if scrub.Set != nil {
		clone.Set = make(map[string]string, len(scrub.Set))
		for name, value := range scrub.Set {
			clone.Set[name] = value
		}
	}
	return clone
}

// bashAcceptedArgs and bashAcceptedArgsNoScripts list the bash tool's schema
// parameters with their types, derived directly from bashSchema so errors stay
// in sync with Spec and SpecFor.
var (
	bashAcceptedArgs          = acceptedArgsFromSchema(bashSchema(core.SpecOptions{}))
	bashAcceptedArgsNoScripts = acceptedArgsFromSchema(bashSchema(core.SpecOptions{ScriptsDisabled: true}))
)

func acceptedArgsFromSchema(raw json.RawMessage) string {
	var schema struct {
		Properties map[string]struct {
			Type string `json:"type"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		return ""
	}
	names := make([]string, 0, len(schema.Properties))
	for name := range schema.Properties {
		names = append(names, name)
	}
	slices.Sort(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		typ := schema.Properties[name].Type
		switch {
		case name == "timeout" && typ != "":
			parts = append(parts, fmt.Sprintf("%s (%s, ms)", name, typ))
		case typ != "":
			parts = append(parts, fmt.Sprintf("%s (%s)", name, typ))
		default:
			parts = append(parts, name)
		}
	}
	return strings.Join(parts, ", ")
}

// Spec describes the tool.
func (t *Tool) Spec() core.ToolSpec {
	return t.SpecFor(core.SpecOptions{})
}

// SpecFor describes the tool adapted to the session's capabilities.
func (t *Tool) SpecFor(opts core.SpecOptions) core.ToolSpec {
	return core.ToolSpec{
		Name:        "bash",
		Description: "Run a shell command in the working directory and return its output.",
		Schema:      bashSchema(opts),
		Class:       core.ClassSideEffecting,
		PrimaryArg:  "command",
		// A command may be long, and the model may know it is long
		// before it starts it.
		Background: core.BackgroundAllowed,
	}
}

func bashSchema(opts core.SpecOptions) json.RawMessage {
	commandDesc := "The command to run with the Bash tool's shell (-c)."
	savedProp := ""
	if !opts.ScriptsDisabled {
		commandDesc += " Supply either command or saved, not both."
		savedProp = "\n    \"saved\": {\"type\": \"string\", \"description\": \"The name of a saved Bash script to run instead of an inline command. Supply either command or saved, not both.\"},"
	}
	timeoutDesc := "Optional timeout in milliseconds. A foreground call is capped at 600000 (10 minutes) and never runs past the configured bash timeout when one is set."
	if !opts.JobsDisabled {
		timeoutDesc += " A background call runs under the job timeout, and this value extends it, up to 4 hours."
	}
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "command": {"type": "string", "description": "` + commandDesc + `"},` + savedProp + `
    "args": {"type": "array", "items": {"type": "string"}, "description": "Optional string arguments bound to $1, $2, ... as data, never as source text."},
    "input": {"type": "string", "description": "Optional text supplied to the command on stdin. Omitted reads the null device."},
    "timeout": {"type": "number", "description": "` + timeoutDesc + `"},
    "description": {"type": "string", "description": "Optional summary of what the command does. The event stream and the transcript show it; a permission ask still shows the command."}
  }
,"additionalProperties":false}`)
}

// args are the tool's arguments.
type args struct {
	Command string   `json:"command"`
	Saved   string   `json:"saved"`
	Args    []string `json:"args"`
	Input   *string  `json:"input"`
	// Timeout is the requested timeout in milliseconds. It is a float so
	// that any JSON number in float64 range decodes, in any form.
	Timeout *float64 `json:"timeout"`
	// Description is a summary the model may volunteer, as Claude Code's
	// bash tool does. The summary the event stream and the transcript
	// show is the description when it says something, and the command
	// otherwise. It never reaches the canonical key, the evidence or a
	// permission ask: the command alone is what runs and what a rule
	// matches.
	Description string `json:"description"`
}

// prepared is a validated bash call.
type prepared struct {
	workspace    *core.Workspace
	workspaceEnv map[string]string
	// projection is the sanitized remote workspace metadata; it carries no
	// connection configuration.
	projection *core.WorkspaceProjection
	command    string
	argData    []string
	input      *string
	script     *core.ScriptRef
	// description is the model's summary of the call, when it supplied
	// one.
	description string
	// timeout is the bound the call asked for, already clamped to
	// MaxCallTimeout. Zero means the call asked for none.
	timeout time.Duration
	// jobTimeout is the bound a job of this call asked for, already
	// clamped to poo.MaxJobTimeout. Zero means the call asked for none.
	jobTimeout time.Duration
	// rawArgs is the normalized, stripped argument object the call was
	// prepared with. A remote call keeps it and replaces only saved.
	rawArgs json.RawMessage
}

// ScriptUse names the saved definition the call resolved to.
func (p *prepared) ScriptUse() *core.ScriptRef { return p.script }

// ResolvedArguments returns the resolved command and arguments.
func (p *prepared) ResolvedArguments() json.RawMessage {
	return p.CanonicalKey()
}

// RemoteArguments returns the effective arguments for a remote host.
// It keeps the normalized, stripped arguments and replaces only the
// saved script with the source text Prepare resolved. The args, input,
// timeout and description fields stay as they were. The replacement
// never restores a field the core stripped from the call.
func (p *prepared) RemoteArguments(args json.RawMessage) json.RawMessage {
	if p.script == nil {
		return args
	}
	source := p.rawArgs
	if len(source) == 0 {
		source = args
	}
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(source, &fields); err != nil || fields == nil {
		return args
	}
	delete(fields, "saved")
	command, err := json.Marshal(p.command)
	if err != nil {
		return args
	}
	fields["command"] = command
	encoded, err := json.Marshal(fields)
	if err != nil {
		return args
	}
	return encoded
}

// Summary describes the call for a human reader.
//
// The model's description is the better line when it supplied one; an
// absent, empty or blank description falls back to the command.
func (p *prepared) Summary() string { return p.location() + p.commandSummary() }
func (p *prepared) location() string {
	switch {
	case p.workspace != nil:
		return fmt.Sprintf("[%s: %q preset %q] ", p.workspace.Name, p.workspace.Path, p.workspace.Preset)
	case p.projection != nil:
		return p.projection.Location()
	default:
		return ""
	}
}
func (p *prepared) commandSummary() string {
	if strings.TrimSpace(p.description) != "" {
		return p.description
	}
	if p.script != nil && p.description == "" {
		return fmt.Sprintf("%s: %s", p.script.Name, p.command)
	}
	return p.command
}

// AskSummary describes the call for a permission ask.
//
// The description is model-authored, so a permission decision never
// reads it: the ask shows the command the model asked to run, together
// with the positional arguments and stdin that determine what it does.
func (p *prepared) AskSummary() string { return p.location() + p.askCommand() }
func (p *prepared) askCommand() string {
	if len(p.argData) == 0 && p.input == nil {
		return p.command
	}
	var b strings.Builder
	b.WriteString(p.command)
	if len(p.argData) > 0 {
		b.WriteString("\nargs:")
		for i, arg := range p.argData {
			fmt.Fprintf(&b, "\n  $%d: %s", i+1, askValue(arg))
		}
	}
	if p.input != nil {
		fmt.Fprintf(&b, "\nstdin: %s", askValue(*p.input))
	}
	return b.String()
}

// askValue clips a permission-ask input value so a large payload cannot
// hide the command it belongs to.
func askValue(value string) string {
	const limit = 400
	runes := []rune(value)
	if len(runes) <= limit {
		return strconv.Quote(value)
	}
	return strconv.Quote(string(runes[:limit])) + fmt.Sprintf(" … (%d more characters)", len(runes)-limit)
}

// CanonicalKey returns the call's prepared input.
func (p *prepared) CanonicalKey() json.RawMessage {
	if p.projection != nil {
		key, _ := json.Marshal(struct {
			Command   string                    `json:"command"`
			Args      []string                  `json:"args,omitempty"`
			Input     *string                   `json:"input,omitempty"`
			Workspace *core.WorkspaceProjection `json:"workspace,omitempty"`
		}{p.command, p.argData, p.input, p.projection})
		return key
	}
	key, _ := json.Marshal(struct {
		Command   string          `json:"command"`
		Args      []string        `json:"args,omitempty"`
		Input     *string         `json:"input,omitempty"`
		Workspace *core.Workspace `json:"workspace,omitempty"`
	}{p.command, p.argData, p.input, p.workspace})
	return key
}

// EvidenceArguments returns the arguments a decision model may see.
func (p *prepared) EvidenceArguments() json.RawMessage {
	return p.CanonicalKey()
}

// commandAliases are the cross-harness spellings of bash's command key.
var commandAliases = map[string]string{
	"cmd":    "command",
	"script": "command",
}

// timeoutSecondsAliases are the cross-harness spellings of a timeout in
// seconds.
var timeoutSecondsAliases = []string{"timeout_seconds", "timeoutSeconds", "timeout_sec"}

// NormalizeArgs rewrites common cross-harness argument aliases to bash's
// canonical schema keys. A numeric-string timeout becomes a number, and a
// seconds-based timeout alias becomes milliseconds under timeout. A value that
// cannot be converted is left in place for schema validation to refuse.
func (t *Tool) NormalizeArgs(raw json.RawMessage) json.RawMessage {
	return jsonutil.RewriteObject(raw, normalizeArgs)
}

func normalizeArgs(m map[string]any) bool {
	changed := jsonutil.RewriteAliasMap(m, commandAliases)
	if v, ok := m["timeout"]; ok {
		if s, isString := v.(string); isString {
			if f, ok := parseFiniteNumber(s); ok {
				m["timeout"] = f
				changed = true
			}
		}
	}
	for _, alias := range timeoutSecondsAliases {
		v, ok := m[alias]
		if !ok {
			continue
		}
		if _, present := m["timeout"]; present {
			continue
		}
		seconds, ok := finiteNumber(v)
		if !ok || seconds <= 0 {
			continue
		}
		ms := seconds * 1000
		if math.IsInf(ms, 0) || math.IsNaN(ms) {
			continue
		}
		m["timeout"] = ms
		delete(m, alias)
		changed = true
	}
	return changed
}

// finiteNumber reads a JSON number or numeric string as a finite float64.
func finiteNumber(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		return n, true
	case string:
		return parseFiniteNumber(n)
	}
	return 0, false
}

// parseFiniteNumber parses a numeric string, rejecting NaN, infinities and
// anything that does not parse.
func parseFiniteNumber(s string) (float64, bool) {
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

// Prepare validates the arguments.
func (t *Tool) Prepare(raw json.RawMessage, env core.PrepareEnv) (core.Prepared, error) {
	// Sandboxed executors may use the working directory as a writable mount.
	// A remote workspace runs on the host under its own containment, so the
	// client executor does not need to be local.
	if env.Workspace != nil && !env.Remote {
		if _, local := t.executor().(*Local); !local {
			return nil, core.InvalidArgsf("bash: workspace selection requires the local executor")
		}
	}
	var a args
	if err := jsonutil.DecodeStrict(raw, &a); err != nil {
		return nil, core.InvalidArgsf("bash: %v", err)
	}
	if (a.Command == "") == (a.Saved == "") {
		if env.ScriptsDisabled && a.Command == "" && a.Saved == "" {
			return nil, core.InvalidArgsf("bash: command is required; bash accepts: %s", bashAcceptedArgsNoScripts)
		}
		return nil, core.InvalidArgsf("bash: supply exactly one of command or saved; bash accepts: %s", bashAcceptedArgs)
	}
	var ref *core.ScriptRef
	if a.Saved != "" {
		if env.Scripts == nil {
			return nil, core.InvalidArgsf("bash: saved scripts are not available in this session")
		}
		def, err := env.Scripts.ResolveScript(core.ScriptEngineBash, a.Saved)
		if err != nil {
			return nil, core.InvalidArgsf("bash: %v", err)
		}
		a.Command = def.Source
		ref = &core.ScriptRef{Name: def.Name, Engine: def.Engine, Revision: def.Revision, Sha256: def.Sha256}
	}
	if strings.TrimSpace(a.Command) == "" {
		return nil, core.InvalidArgsf("bash: command must not be empty")
	}
	shorthand := ""
	if !env.DisableBackgroundShorthand {
		if _, name, _ := backgroundStatement(a.Command); name != "" {
			shorthand = name
		}
	}
	if shorthand == "setsid" && !t.detachSupported() {
		return nil, core.InvalidArgsf("%s", core.ErrDetachUnsupported)
	}
	if err := checkSleepWait(a.Command, env.RunningJobs, env.SleepWaitThreshold); err != nil {
		return nil, err
	}
	if shorthand != "" {
		if shorthand == "setsid" && env.Background {
			return nil, core.InvalidArgsf(setsidBackgroundError)
		}
		if a.Input != nil {
			return nil, core.InvalidArgsf("bash: services do not accept stdin input")
		}
		if shorthand == "nohup" {
			return nil, core.InvalidArgsf("bash: nohup CMD & requires a top-level inline service call")
		}
	}
	return &prepared{workspace: env.Workspace, workspaceEnv: env.WorkspaceEnv, projection: env.WorkspaceProjection, command: a.Command, argData: a.Args, input: a.Input, script: ref, description: a.Description, timeout: requestedTimeout(a.Timeout), jobTimeout: requestedJobTimeout(a.Timeout), rawArgs: slices.Clone(raw)}, nil
}

// requestedTimeout turns a call's `timeout`, in milliseconds, into the
// bound it asks for. A value past MaxCallTimeout is clamped rather than
// refused, so a call never fails over its size. Zero, below zero, or no
// value means the call asked for none.
func requestedTimeout(ms *float64) time.Duration {
	if ms == nil || *ms <= 0 {
		return 0
	}
	if *ms >= float64(MaxCallTimeout.Milliseconds()) {
		return MaxCallTimeout
	}
	return time.Duration(*ms * float64(time.Millisecond))
}

// requestedJobTimeout turns a call's `timeout`, in milliseconds, into
// the job bound it asks for. A job may run longer than a foreground
// call, so its ceiling is poo.MaxJobTimeout rather than MaxCallTimeout.
// Zero, below zero, or no value means the call asked for none.
func requestedJobTimeout(ms *float64) time.Duration {
	if ms == nil || *ms <= 0 {
		return 0
	}
	if *ms >= float64(core.MaxJobTimeout.Milliseconds()) {
		return core.MaxJobTimeout
	}
	return time.Duration(*ms * float64(time.Millisecond))
}

// resolveTimeout chooses the bound a call runs under.
//
// The configured timeout, from the settings or the tool, is the operator's
// bound: it is the default, and a call's own timeout may shorten it but
// never pass it. With nothing configured, a call may ask for up to
// MaxCallTimeout, and DefaultTimeout applies when it asks for none.
func resolveTimeout(requested time.Duration, settings core.ToolSettings, tool time.Duration) time.Duration {
	configured := time.Duration(0)
	switch {
	case settings.BashTimeoutS > 0:
		configured = time.Duration(settings.BashTimeoutS) * time.Second
	case settings.BashTimeoutNS > 0:
		configured = time.Duration(settings.BashTimeoutNS)
	case tool > 0:
		configured = tool
	}
	if configured > 0 {
		if requested > 0 && requested < configured {
			return requested
		}
		return configured
	}
	if requested > 0 {
		return requested
	}
	return DefaultTimeout
}

// CanBackgroundRunningCall reports that Bash can finish under a job without restarting.
func (*Tool) CanBackgroundRunningCall() bool { return true }

// ForegroundTimeout returns the call's resolved foreground timeout bound.
func (t *Tool) ForegroundTimeout(in core.Prepared, settings core.ToolSettings) time.Duration {
	p, ok := in.(*prepared)
	if !ok {
		return 0
	}
	return resolveTimeout(p.timeout, settings, t.Timeout)
}

// RemoteSettings returns the settings a remote host runs a Bash call with.
// The session's configured timeout wins over the tool instance's own; a
// tool timeout the session does not override travels in nanoseconds.
func (t *Tool) RemoteSettings(settings core.ToolSettings) core.ToolSettings {
	if settings.BashTimeoutS <= 0 && settings.BashTimeoutNS <= 0 && t.Timeout > 0 {
		settings.BashTimeoutNS = int64(t.Timeout)
	}
	if t.ObservationCap > 0 {
		settings.ObservationCapChars = t.ObservationCap
	}
	return settings
}

// JobTimeout returns the job bound the call asked for.
//
// The bound is the call's own `timeout`, which the core extends the
// job's timeout with. It is the ask, not the job's final bound: the
// session's jobs.timeout_s stays the floor, and poo.MaxJobTimeout the
// ceiling.
func (t *Tool) JobTimeout(in core.Prepared, _ core.ToolSettings) time.Duration {
	p, ok := in.(*prepared)
	if !ok {
		return 0
	}
	return p.jobTimeout
}

func (t *Tool) executor() exec.Executor {
	if t.Executor == nil {
		return NewLocal()
	}
	return t.Executor
}

// detachSupported reports whether the executor permits detaching a service.
func (t *Tool) detachSupported() bool {
	return exec.CapabilitiesOf(t.executor()).Detach
}

// CanDetachService reports whether the executor can release a contained
// service. Service promotion needs both detach capability and the
// ServiceStarter contract that runs the service; a launch-only Detacher
// keeps its detached launches without advertising service promotion.
func (t *Tool) CanDetachService() bool {
	if !t.detachSupported() {
		return false
	}
	_, ok := t.executor().(exec.ServiceStarter)
	return ok
}

// Call runs the command.
func (t *Tool) Call(ctx context.Context, in core.Prepared, env core.ToolEnv) (core.ToolResult, error) {
	p, ok := in.(*prepared)
	if !ok {
		return core.ToolResult{}, errors.New("bash: prepared value is not a bash call")
	}

	if p.workspace != nil {
		env.WorkingDir = p.workspace.Path
		if len(p.workspaceEnv) > 0 {
			env.Env = exec.ScrubEnv(env.Env, exec.Scrub{Set: p.workspaceEnv})
		}
	}
	timeout := resolveTimeout(p.timeout, env.Settings, t.Timeout)

	cap := t.ObservationCap
	if cap <= 0 {
		cap = env.Settings.ObservationCapChars
	}
	if cap <= 0 {
		cap = ObservationCapMax
	}

	started := time.Now()
	res, err := t.run(ctx, p.command, p.argData, p.input, env, timeout)
	if errors.Is(err, core.ErrJobDetached) {
		return core.ToolResult{Text: res.detachedReceipt}, core.ErrJobDetached
	}
	if err != nil {
		return core.ToolResult{}, err
	}

	elapsed := time.Since(started)
	localTimeout := timeout
	if env.JobID != "" {
		localTimeout = 0
	}
	timeout = StopTimeout(ctx, localTimeout, started, elapsed, res.timedOut)
	text, structured, saved := renderObservation(Observation{
		ExitCode:         res.exitCode,
		TimedOut:         res.timedOut,
		Timeout:          timeout,
		Elapsed:          elapsed,
		Signal:           res.signal,
		Output:           res.output.String(),
		Stderr:           res.stderr.String(),
		Truncated:        res.output.Truncated() || res.stderr.Truncated(),
		OutputTail:       res.output.Tail(),
		TotalChars:       res.output.TotalRunes(),
		StderrTail:       res.stderr.Tail(),
		StderrTotalChars: res.stderr.TotalRunes(),
		StdinIncomplete:  res.stdinIncomplete,
		NoBackground:     env.JobsDisabled,
		Cap:              cap,
	}, res.output, res.stderr)
	for _, path := range saved {
		t.recordSpill(env.SessionID, path)
	}

	return core.ToolResult{
		Text:       text,
		Structured: structured,
		// A timed-out call is a recoverable error: the model has to see
		// that it failed, or it will read the partial output as a
		// finished command. A process that died by a signal has no return
		// code and failed the same way.
		IsError: res.timedOut || res.cancelled || res.exitCode == nil || res.stdinIncomplete,
	}, nil
}
