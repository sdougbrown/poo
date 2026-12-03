// Package wake implements the one-shot wake tool.
//
// A wake is a tool call the core runs in the background: it returns at
// once with a receipt, the model ends its turn, and the call's result
// arrives later with a payload the call asked for. Stage one covers a
// timer and an optional shell command run once at fire time.
package wake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/exec"
	"github.com/sdougbrown/poo/internal/jsonutil"
	"github.com/sdougbrown/poo/tool/bash"
	"mvdan.cc/sh/v3/syntax"
)

// Defaults for the wake tool.
const (
	// ThenTimeout bounds the optional command run at fire time.
	ThenTimeout = 60 * time.Second
	// OutputCap is how much of the command's combined output is kept.
	OutputCap = 6 * 1024
	// SnapshotMaxLines is how many jobs the default payload lists.
	SnapshotMaxLines = 40
	// maxAfterSeconds keeps a request inside time.Duration's range. A
	// wait past the job timeout is capped before it is used, so this
	// only guards the arithmetic.
	maxAfterSeconds = 1e9
	// receiptSnippetRunes is how much of `then` the receipt shows.
	receiptSnippetRunes = 120
)

// Tool is the wake tool.
type Tool struct {
	// Executor runs `then`. Nil means the local executor.
	Executor exec.Executor
	// after is the timer the wait blocks on. Nil means time.After.
	after func(time.Duration) <-chan time.Time
}

// Option configures a wake tool.
type Option func(*Tool)

// WithExecutor gives the tool the executor its command runs through.
func WithExecutor(e exec.Executor) Option {
	return func(t *Tool) { t.Executor = e }
}

// WithTimer replaces the tool's timer.
//
// A test uses it so a wake need not wait for the wall clock. Nil
// restores time.After.
func WithTimer(after func(time.Duration) <-chan time.Time) Option {
	return func(t *Tool) { t.after = after }
}

// New returns a wake tool.
func New(opts ...Option) *Tool {
	t := &Tool{}
	for _, opt := range opts {
		opt(t)
	}
	return t
}

// Spec describes the tool.
func (t *Tool) Spec() poo.ToolSpec {
	return poo.ToolSpec{
		Name:        poo.WakeToolName,
		Description: "Schedule a one-shot wake. End your turn and this call's result arrives when the timer fires, optionally after running one shell command.",
		Schema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "after_s": {"type": "number", "minimum": 1, "description": "Seconds to wait before waking, at least 1 and capped below the job timeout."},
    "then": {"type": "string", "description": "Optional shell command run once when the wake fires, in the working directory. Its combined output is the wake's payload."}
  },
  "required": ["after_s"]
,"additionalProperties":false}`),
		Class:      poo.ClassSideEffecting,
		Background: poo.BackgroundAlways,
		PrimaryArg: "then",
	}
}

// args are the tool's arguments.
type args struct {
	// AfterS is the wait in seconds. It is a pointer so a missing value
	// is told apart from zero.
	AfterS *float64 `json:"after_s"`
	// Then is the command run at fire time, empty when the wake only
	// reports a status snapshot.
	Then string `json:"then"`
}

// Prepare validates the arguments.
func (t *Tool) Prepare(raw json.RawMessage, env poo.PrepareEnv) (poo.Prepared, error) {
	var a args
	if err := jsonutil.DecodeStrict(raw, &a); err != nil {
		return nil, poo.InvalidArgsf("wake: %v", err)
	}
	if a.AfterS == nil {
		return nil, poo.InvalidArgsf("wake: after_s is required")
	}
	if *a.AfterS < 1 {
		return nil, poo.InvalidArgsf("wake: after_s must be at least 1 second")
	}
	seconds := *a.AfterS
	if seconds > maxAfterSeconds {
		seconds = maxAfterSeconds
	}
	then := strings.TrimSpace(a.Then)
	if then != "" && endsInBackground(then) {
		return nil, poo.InvalidArgsf("wake: then runs in the foreground and must not end with &; drop the trailing &")
	}
	return &prepared{
		after: time.Duration(seconds * float64(time.Second)),
		then:  then,
	}, nil
}

// Call waits for the timer, then returns the payload the call asked for.
//
// The call runs as the session's background job, so its context is the
// job's: a cancel or a close ends the wait, and a session's job timeout
// is never reached because the wait is capped below it.
func (t *Tool) Call(ctx context.Context, in poo.Prepared, env poo.ToolEnv) (poo.ToolResult, error) {
	p, ok := in.(*prepared)
	if !ok {
		return poo.ToolResult{}, errors.New("wake: prepared value is not a wake call")
	}
	after := t.after
	if after == nil {
		after = time.After
	}
	select {
	case <-after(waitFor(p.after, env.Settings.JobTimeoutS)):
	case <-ctx.Done():
		return poo.ToolResult{Text: cancelledText}, nil
	}
	if ctx.Err() != nil {
		return poo.ToolResult{Text: cancelledText}, nil
	}
	if p.then != "" {
		return t.runThen(ctx, p.then, env), nil
	}
	return poo.ToolResult{Text: snapshot(env.Jobs, env.JobID)}, nil
}

// cancelledText is the result of a wake that was stopped before it fired.
const cancelledText = "The wake was cancelled before it fired."

// waitFor caps a wait below the session's job timeout.
//
// A wake that outlived the job would be stopped as a timeout before it
// could fire, so the wait stops one second short. A session with no job
// timeout configured falls back to poo.DefaultJobTimeout.
func waitFor(requested time.Duration, timeoutS int) time.Duration {
	timeout := poo.DefaultJobTimeout
	if timeoutS > 0 {
		timeout = time.Duration(timeoutS) * time.Second
	}
	limit := timeout - time.Second
	if limit < time.Second {
		limit = time.Second
	}
	if requested > limit {
		return limit
	}
	return requested
}

// runThen runs the command once and returns its combined output.
//
// A non-zero exit is reported beside the output and is not an error
// result: the command ran, and the model reads what it produced.
func (t *Tool) runThen(ctx context.Context, command string, env poo.ToolEnv) poo.ToolResult {
	executor := t.Executor
	if executor == nil {
		executor = bash.NewLocal()
	}
	runCtx, cancel := context.WithTimeout(ctx, ThenTimeout)
	defer cancel()

	buf := bash.NewCappedBuffer(OutputCap)
	proc, err := executor.Start(runCtx, exec.Command{
		Argv: []string{"/bin/bash", "-c", command},
		Dir:  env.WorkingDir,
		Env:  env.Env,
	}, buf)
	if err != nil {
		switch {
		case ctx.Err() != nil:
			return poo.ToolResult{Text: cancelledText}
		case errors.Is(runCtx.Err(), context.DeadlineExceeded):
			return poo.ToolResult{Text: fmt.Sprintf("[wake: the command timed out after %s]", ThenTimeout)}
		}
		return poo.ToolResult{Text: fmt.Sprintf("wake: the command did not start: %v", err)}
	}
	code, _ := proc.Wait()
	if ctx.Err() != nil {
		return poo.ToolResult{Text: cancelledText}
	}

	text := buf.String()
	if buf.Truncated() {
		text += fmt.Sprintf("\n[wake: output capped at %d KB]", OutputCap/1024)
	}
	switch {
	case errors.Is(runCtx.Err(), context.DeadlineExceeded) && proc.Stopped():
		text += fmt.Sprintf("\n[wake: the command timed out after %s]", ThenTimeout)
	case code >= 0 && code != 0:
		text += fmt.Sprintf("\n[wake: the command exited with status %d]", code)
	case code < 0:
		text += "\n[wake: the command was killed]"
	}
	if text == "" {
		text = "[wake: the command produced no output]"
	}
	return poo.ToolResult{Text: text}
}

// snapshot renders one line per job, then a count of the lines left out.
//
// The wake's own job is not listed: it is the call that fired, not
// something the snapshot reports.
func snapshot(jobs func() []poo.JobInfo, self string) string {
	if jobs == nil {
		return "There are no background jobs."
	}
	var lines []string
	for _, job := range jobs() {
		if job.JobID == self {
			continue
		}
		lines = append(lines, formatJob(job))
	}
	if len(lines) == 0 {
		return "There are no background jobs."
	}
	if len(lines) > SnapshotMaxLines {
		more := len(lines) - SnapshotMaxLines
		lines = append(lines[:SnapshotMaxLines], fmt.Sprintf("… %d more", more))
	}
	return strings.Join(lines, "\n")
}

// formatJob renders one job's line: id · tool · elapsed · status.
func formatJob(job poo.JobInfo) string {
	elapsed := "-"
	if job.StartedAt != "" {
		if start, err := time.Parse(time.RFC3339Nano, job.StartedAt); err == nil {
			elapsed = time.Since(start).Round(time.Second).String()
		}
	}
	status := job.Status
	if status == "" {
		status = "unknown"
	}
	return fmt.Sprintf("%s · %s · %s · %s", job.JobID, job.Tool, elapsed, status)
}

// endsInBackground reports whether the command's last list runs in the
// background. A trailing & would return before the work finished, which
// is not what ending the turn waits for.
func endsInBackground(command string) bool {
	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(command), "")
	if err != nil || len(file.Stmts) == 0 {
		return false
	}
	return file.Stmts[len(file.Stmts)-1].Background
}

// prepared is a validated wake call.
type prepared struct {
	// after is the requested wait, capped only at Call time by the
	// session's job timeout.
	after time.Duration
	// then is the command run at fire time, empty when the wake returns
	// the default snapshot.
	then string
}

// Summary describes the call.
func (p *prepared) Summary() string {
	if p.then == "" {
		return "wake in " + formatWait(p.after)
	}
	return "wake in " + formatWait(p.after) + ": " + snippet(p.then)
}

// CanonicalKey returns the call's prepared input.
//
// Two wakes with the same wait and the same command are the same call,
// so the core can refuse the duplicate; a different wait or command is
// a different wake.
func (p *prepared) CanonicalKey() json.RawMessage {
	key, _ := json.Marshal(struct {
		AfterS float64 `json:"after_s"`
		Then   string  `json:"then,omitempty"`
	}{AfterS: p.after.Seconds(), Then: p.then})
	return key
}

// BackgroundReceipt is the receipt a wake shows when the core accepts
// it.
//
// It does not call the call a job: the model ends its turn, and the
// wake's result is what starts the next one.
func (p *prepared) BackgroundReceipt(jobID string) string {
	wait := formatWait(p.after)
	if p.then == "" {
		return fmt.Sprintf("[wake %s armed · fires in at most %s · end your turn now; you are woken when it fires]", jobID, wait)
	}
	return fmt.Sprintf("[wake %s armed · fires in at most %s · then: %s · end your turn now; you are woken when it fires]", jobID, wait, snippet(p.then))
}

// formatWait renders a wait the way a duration reads: 4m0s, 1m30s, 45s.
func formatWait(d time.Duration) string {
	if d <= 0 {
		return "0s"
	}
	return d.Round(time.Second).String()
}

// snippet collapses a command to one line and caps it for the receipt.
func snippet(command string) string {
	line := strings.Join(strings.Fields(command), " ")
	runes := []rune(line)
	if len(runes) <= receiptSnippetRunes {
		return line
	}
	return string(runes[:receiptSnippetRunes-1]) + "…"
}
