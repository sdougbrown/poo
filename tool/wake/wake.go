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
	"regexp"
	"strings"
	"time"

	"github.com/sdougbrown/poo"
	"github.com/sdougbrown/poo/exec"
	"github.com/sdougbrown/poo/internal/fileio"
	"github.com/sdougbrown/poo/internal/jsonutil"
	"github.com/sdougbrown/poo/protect"
	"github.com/sdougbrown/poo/tool/bash"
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
	// Scrub describes the environment the `then` child gets.
	Scrub exec.Scrub
	// after is the timer the wait blocks on. Nil means time.After.
	after func(time.Duration) <-chan time.Time
	// poll is the ticker a file watch polls on. Nil means time.After.
	poll func(time.Duration) <-chan time.Time
}

// Option configures a wake tool.
type Option func(*Tool)

// WithExecutor gives the tool the executor its command runs through.
func WithExecutor(e exec.Executor) Option {
	return func(t *Tool) { t.Executor = e }
}

// WithScrub gives the tool the rules for the child environment.
func WithScrub(scrub exec.Scrub) Option {
	return func(t *Tool) { t.Scrub = scrub }
}

// WithTimer replaces the tool's timer.
//
// A test uses it so a wake need not wait for the wall clock. Nil
// restores time.After.
func WithTimer(after func(time.Duration) <-chan time.Time) Option {
	return func(t *Tool) { t.after = after }
}

// WithPoll replaces the ticker a file watch polls on.
//
// A test uses it so it can write the file and deliver one tick without
// sleeping. Nil restores time.After.
func WithPoll(poll func(time.Duration) <-chan time.Time) Option {
	return func(t *Tool) { t.poll = poll }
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
		Description: "Schedule a one-shot wake on a timer or a watched file. End your turn and this call's result arrives when it fires, optionally after running one shell command.",
		Schema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "after_s": {"type": "number", "minimum": 1, "description": "Seconds to wait before waking, at least 1 and capped below the job timeout. Optional when path and pattern are set."},
    "then": {"type": "string", "description": "Optional shell command run once when the wake fires, in the working directory. Its combined output is the wake's payload."},
    "path": {"type": "string", "description": "A file to watch. Give it with pattern. A missing file is watched for its appearance."},
    "pattern": {"type": "string", "description": "A Go RE2 regular expression matched against the watched file. Give it with path."},
    "every_s": {"type": "number", "minimum": 1, "maximum": 1000000000, "description": "Seconds between file polls. Default 5, minimum 1."},
    "tail_lines": {"type": "integer", "minimum": 0, "maximum": 100, "description": "Lines of the file in the default payload. Default 20, maximum 100."},
    "context": {"type": "integer", "minimum": 0, "description": "Lines around each match in the default payload. Default 3, minimum 0."},
    "on_job": {"type": "string", "description": "Optional id of a running job to pair with. If that job ends first, the wake is cancelled and that job's result is the wake."}
  }
,"additionalProperties":false}`),
		Class:      poo.ClassSideEffecting,
		Background: poo.BackgroundAlways,
		PrimaryArg: "then",
	}
}

// args are the tool's arguments.
type args struct {
	// AfterS is the wait in seconds. It is a pointer so a missing value
	// is told apart from zero, and it is optional when a watch is set.
	AfterS *float64 `json:"after_s"`
	// Then is the command run at fire time, empty when the wake only
	// reports a status snapshot or a match.
	Then string `json:"then"`
	// Path is the file to watch, empty when the wake is a timer only.
	Path string `json:"path"`
	// Pattern is the expression matched in the watched file, empty when
	// the wake is a timer only.
	Pattern string `json:"pattern"`
	// EveryS is the poll cadence in seconds. Nil means DefaultEvery.
	EveryS *float64 `json:"every_s"`
	// TailLines is how many lines of the file the payload carries. Nil
	// means DefaultTailLines.
	TailLines *int `json:"tail_lines"`
	// Context is how many lines around a match the payload carries. Nil
	// means DefaultContext.
	Context *int `json:"context"`
	// OnJob names a running job to pair with. If that job ends first,
	// the wake is cancelled and its result is the wake.
	OnJob string `json:"on_job"`
}

// Prepare validates the arguments.
func (t *Tool) Prepare(raw json.RawMessage, env poo.PrepareEnv) (poo.Prepared, error) {
	var a args
	if err := jsonutil.DecodeStrict(raw, &a); err != nil {
		return nil, poo.InvalidArgsf("wake: %v", err)
	}
	pathArg := strings.TrimSpace(a.Path)
	hasPath := pathArg != ""
	hasPattern := a.Pattern != ""
	if hasPath != hasPattern {
		return nil, poo.InvalidArgsf("wake: path and pattern must be given together")
	}

	var watch *watcher
	if hasPath {
		pattern, err := regexp.Compile(a.Pattern)
		if err != nil {
			return nil, poo.InvalidArgsf("wake: pattern is not a valid regular expression: %v", err)
		}
		// The path is resolved once for the checks, but the watch opens
		// the named path so a replacement after arming is visible.
		named := fileio.Resolve(pathArg, env.WorkingDir)
		abs := protect.Resolve(named)
		if env.RestrictRead && !fileio.Reachable(env, abs) {
			return nil, poo.InvalidArgsf("wake: path is outside the working directory: %s", pathArg)
		}
		protected, err := protect.Guarded(env.ProtectedPaths, abs)
		if err != nil {
			return nil, poo.InvalidArgsf("wake: %v", err)
		}
		if protected {
			return nil, poo.InvalidArgsf("wake: path is protected by configuration: %s", pathArg)
		}

		every := DefaultEvery
		if a.EveryS != nil {
			if *a.EveryS < 1 {
				return nil, poo.InvalidArgsf("wake: every_s must be at least 1 second")
			}
			if *a.EveryS > maxAfterSeconds {
				return nil, poo.InvalidArgsf("wake: every_s must be at most %v seconds", maxAfterSeconds)
			}
			every = time.Duration(*a.EveryS * float64(time.Second))
		}
		tailLines := DefaultTailLines
		if a.TailLines != nil {
			if *a.TailLines < 0 || *a.TailLines > MaxTailLines {
				return nil, poo.InvalidArgsf("wake: tail_lines must be between 0 and %d", MaxTailLines)
			}
			tailLines = *a.TailLines
		}
		contextLines := DefaultContext
		if a.Context != nil {
			if *a.Context < 0 {
				return nil, poo.InvalidArgsf("wake: context must not be negative")
			}
			contextLines = *a.Context
		}
		watch = &watcher{
			path:      named,
			resolved:  abs,
			env:       env,
			label:     pathArg,
			pattern:   pattern,
			every:     every,
			tailLines: tailLines,
			context:   contextLines,
		}
	}

	if a.AfterS == nil && watch == nil {
		return nil, poo.InvalidArgsf("wake: after_s or a path and pattern is required")
	}
	var after time.Duration
	if a.AfterS != nil {
		if *a.AfterS < 1 {
			return nil, poo.InvalidArgsf("wake: after_s must be at least 1 second")
		}
		seconds := *a.AfterS
		if seconds > maxAfterSeconds {
			seconds = maxAfterSeconds
		}
		after = time.Duration(seconds * float64(time.Second))
	}

	then := strings.TrimSpace(a.Then)
	if then != "" && bash.EndsInBackground(then) {
		return nil, poo.InvalidArgsf("wake: then runs in the foreground and must not end with &; drop the trailing &")
	}
	return &prepared{
		after: after,
		then:  then,
		watch: watch,
		onJob: strings.TrimSpace(a.OnJob),
	}, nil
}

// Call waits for the timer or a watched file, then returns the payload
// the call asked for.
//
// The call runs as the session's background job, so its context is the
// job's: a cancel or a close ends the wait, and a session's job timeout
// is never reached because the wait is capped below it.
func (t *Tool) Call(ctx context.Context, in poo.Prepared, env poo.ToolEnv) (poo.ToolResult, error) {
	p, ok := in.(*prepared)
	if !ok {
		return poo.ToolResult{}, errors.New("wake: prepared value is not a wake call")
	}
	if p.watch != nil {
		return t.callWatch(ctx, p, env)
	}
	after := t.after
	if after == nil {
		after = time.After
	}
	select {
	case <-after(waitFor(p.after, env.JobTimeout)):
	case <-ctx.Done():
		return poo.ToolResult{Text: stopText(ctx)}, nil
	}
	if ctx.Err() != nil {
		return poo.ToolResult{Text: stopText(ctx)}, nil
	}
	if p.then != "" {
		return t.runThen(ctx, p.then, env), nil
	}
	return poo.ToolResult{Text: snapshot(env.Jobs, env.JobID)}, nil
}

// callWatch waits for the timer or a match in the watched file.
//
// The existing tail is scanned before the wait, so a match that is
// already there fires at arm time. With both a timer and a watch,
// whichever fires first wins; with a watch alone, the wait is the
// job-timeout cap.
func (t *Tool) callWatch(ctx context.Context, p *prepared, env poo.ToolEnv) (poo.ToolResult, error) {
	w := *p.watch
	matched, data, err := w.scanTail()
	if err != nil {
		return watchReadResult(&w, err), nil
	}
	if matched {
		return t.fireWatch(ctx, p, env, &w, func() (string, error) {
			return w.matchPayload(data, alreadyArmedNote)
		})
	}

	after := t.after
	if after == nil {
		after = time.After
	}
	poll := t.poll
	if poll == nil {
		poll = time.After
	}
	wait := waitFor(p.after, env.JobTimeout)
	timer := after(wait)
	next := poll(w.every)
	for {
		select {
		case <-ctx.Done():
			return poo.ToolResult{Text: stopText(ctx)}, nil
		case <-timer:
			return t.fireWatch(ctx, p, env, &w, func() (string, error) {
				return w.deadlinePayload(wait)
			})
		case <-next:
			matched, data, err := w.poll()
			if err != nil {
				return watchReadResult(&w, err), nil
			}
			if matched {
				return t.fireWatch(ctx, p, env, &w, func() (string, error) {
					return w.matchPayload(data, matchNote)
				})
			}
			next = poll(w.every)
		}
	}
}

// fireWatch returns a watch's result: the command's output when `then`
// is set, and the computed payload otherwise.
func (t *Tool) fireWatch(ctx context.Context, p *prepared, env poo.ToolEnv, w *watcher, payload func() (string, error)) (poo.ToolResult, error) {
	if p.then != "" {
		return t.runThen(ctx, p.then, env), nil
	}
	text, err := payload()
	if err != nil {
		return watchReadResult(w, err), nil
	}
	return poo.ToolResult{Text: text}, nil
}

// watchReadResult is the model-facing result of a watch read that could
// not finish. A changed path is a plain explanation, never the new
// target's bytes.
func watchReadResult(w *watcher, err error) poo.ToolResult {
	if errors.Is(err, errWatchPathChanged) {
		return poo.ToolResult{Text: pathChangedText}
	}
	return poo.ToolResult{Text: fmt.Sprintf("wake: could not read %s: %v", w.label, err)}
}

// cancelledText is the result of a wake that was stopped before it fired.
const cancelledText = "The wake was cancelled before it fired."

// supersededText is the record-only result of a wake retired because the
// job it watched ended first.
const supersededText = "The wake was superseded: the job it watched ended, and that job's result is the wake."

// stopText is the result of a wake stopped by its context. A superseded
// stop is recorded but never delivered: the watched job's result is the
// wake.
func stopText(ctx context.Context) string {
	if errors.Is(context.Cause(ctx), poo.ErrJobSuperseded) {
		return supersededText
	}
	return cancelledText
}

// waitFor caps a wait below the session's job timeout.
//
// A wake that outlived the job would be stopped as a timeout before it
// could fire, so the wait stops one second short. A requested wait of
// zero is a watch with no timer, whose deadline is the cap itself. A
// session with no job timeout configured falls back to
// poo.DefaultJobTimeout.
func waitFor(requested, jobTimeout time.Duration) time.Duration {
	limit := jobCap(jobTimeout)
	if requested <= 0 || requested > limit {
		return limit
	}
	return requested
}

// jobCap is the longest wait a job can carry.
func jobCap(jobTimeout time.Duration) time.Duration {
	if jobTimeout <= 0 {
		jobTimeout = poo.DefaultJobTimeout
	}
	limit := jobTimeout - time.Second
	if limit < time.Second {
		limit = time.Second
	}
	return limit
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
	if env.SetProgress != nil {
		// A long `then` run is a job call like any other: its output
		// feeds the tail another wake's snapshot can show.
		env.SetProgress(buf.String)
	}
	proc, err := executor.Start(runCtx, exec.Command{
		Argv: []string{"/bin/bash", "-c", command},
		Dir:  env.WorkingDir,
		Env:  exec.ScrubEnv(env.Env, t.Scrub),
	}, buf)
	if err != nil {
		switch {
		case ctx.Err() != nil:
			return poo.ToolResult{Text: stopText(ctx)}
		case errors.Is(runCtx.Err(), context.DeadlineExceeded):
			return poo.ToolResult{Text: fmt.Sprintf("[wake: the command timed out after %s]", ThenTimeout)}
		}
		return poo.ToolResult{Text: fmt.Sprintf("wake: the command did not start: %v", err)}
	}
	code, _ := proc.Wait()
	if ctx.Err() != nil {
		return poo.ToolResult{Text: stopText(ctx)}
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

// snapshot renders one line per job, two lines of a running job's
// output, then a count of the jobs left out.
//
// The wake's own job is not listed: it is the call that fired, not
// something the snapshot reports. The cap counts rendered lines, so a
// session with many chatty jobs cannot flood the model.
func snapshot(jobs func() []poo.JobInfo, self string) string {
	if jobs == nil {
		return "There are no background jobs."
	}
	var listed []poo.JobInfo
	for _, job := range jobs() {
		if job.JobID == self {
			continue
		}
		listed = append(listed, job)
	}
	if len(listed) == 0 {
		return "There are no background jobs."
	}
	var blocks []string
	used := 0
	taken := 0
	hasRunning := false
	for _, job := range listed {
		block := formatJob(job)
		lines := strings.Count(block, "\n") + 1
		if taken > 0 && used+lines > SnapshotMaxLines {
			break
		}
		blocks = append(blocks, block)
		used += lines
		taken++
		if job.Tool != poo.FeedToolName && job.Status == poo.JobRunning {
			hasRunning = true
		}
	}
	if taken < len(listed) {
		blocks = append(blocks, fmt.Sprintf("… %d more", len(listed)-taken))
	}
	text := strings.Join(blocks, "\n")
	if hasRunning {
		text += "\n" + poo.RunningJobsHintText
	}
	return text
}

// formatJob renders one job's line (id · tool · elapsed · status) and up
// to two lines of its output underneath, indented by two spaces.
//
// The wake listing deliberately differs from the jobs tool's: a running
// job's payload carries up to two tail lines, while the jobs tool stays
// status-only. Do not merge the two renderers.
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
	if job.Tool == poo.FeedToolName {
		// A feed has no call to describe and no tail: the jobs tool's
		// feed shape is id · tool · status · elapsed.
		return fmt.Sprintf("%s · %s · %s · %s", job.JobID, job.Tool, status, elapsed)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s · %s · %s · %s", job.JobID, job.Tool, elapsed, status)
	for _, line := range job.Tail {
		b.WriteString("\n  ")
		b.WriteString(line)
	}
	return b.String()
}

// prepared is a validated wake call.
type prepared struct {
	// after is the requested wait, capped only at Call time by the
	// session's job timeout. It is zero for a watch with no timer.
	after time.Duration
	// then is the command run at fire time, empty when the wake returns
	// the default payload.
	then string
	// watch is the file watch, or nil for a timer-only wake.
	watch *watcher
	// onJob is the running job this wake retires with, or "" when it
	// watches none.
	onJob string
}

// WatchedJob returns the job this wake retires with.
//
// The core records the dependency when the wake arms. If the job ends
// first, the core cancels the wake and delivers only the job's result.
func (p *prepared) WatchedJob() string { return p.onJob }

// Summary describes the call.
func (p *prepared) Summary() string {
	summary := ""
	if p.after > 0 {
		summary = "wake in " + formatWait(p.after)
	}
	if p.watch != nil {
		condition := "when " + snippet(p.watch.pattern.String()) + " matches " + p.watch.label
		if summary == "" {
			summary = "wake " + condition
		} else {
			summary += " or " + condition
		}
	}
	if p.then != "" {
		summary += ": " + snippet(p.then)
	}
	if p.onJob != "" {
		if summary != "" {
			summary += "; "
		}
		summary += "stops if " + p.onJob + " ends first"
	}
	return summary
}

// AskSummary describes the call for a permission ask.
//
// The summary is model-authored, and a permission decision must see the
// command that will run, not a shortened form of it. A wake with no
// command has no command to show, so its condition is the ask.
func (p *prepared) AskSummary() string {
	if p.then != "" {
		return p.then
	}
	return p.Summary()
}

// BackgroundOutsideSource names the wake as the source of its result.
func (p *prepared) BackgroundOutsideSource() string { return "wake" }

// CanonicalKey returns the call's prepared input.
//
// Two wakes with the same timer, watch, command and watched job are the
// same call, so the core can refuse the duplicate; a different field is a
// different wake.
func (p *prepared) CanonicalKey() json.RawMessage {
	key := struct {
		AfterS    float64 `json:"after_s,omitempty"`
		Then      string  `json:"then,omitempty"`
		Path      string  `json:"path,omitempty"`
		Pattern   string  `json:"pattern,omitempty"`
		EveryS    float64 `json:"every_s,omitempty"`
		TailLines int     `json:"tail_lines,omitempty"`
		Context   int     `json:"context,omitempty"`
		OnJob     string  `json:"on_job,omitempty"`
	}{AfterS: p.after.Seconds(), Then: p.then, OnJob: p.onJob}
	if p.watch != nil {
		key.Path = p.watch.path
		key.Pattern = p.watch.pattern.String()
		key.EveryS = p.watch.every.Seconds()
		key.TailLines = p.watch.tailLines
		key.Context = p.watch.context
	}
	encoded, _ := json.Marshal(key)
	return encoded
}

// BackgroundReceipt is the receipt a wake shows when the core accepts
// it.
//
// It does not call the call a job: the model ends its turn, and the
// wake's result is what starts the next one.
func (p *prepared) BackgroundReceipt(jobID string) string {
	parts := []string{"[wake " + jobID + " armed"}
	switch {
	case p.after > 0 && p.watch != nil:
		parts = append(parts, "fires in at most "+formatWait(p.after)+" or when "+snippet(p.watch.pattern.String())+" matches "+p.watch.label)
	case p.after > 0:
		parts = append(parts, "fires in at most "+formatWait(p.after))
	case p.watch != nil:
		parts = append(parts, "fires when "+snippet(p.watch.pattern.String())+" matches "+p.watch.label)
	}
	if p.then != "" {
		parts = append(parts, "then: "+snippet(p.then))
	}
	if p.onJob != "" {
		parts = append(parts, "stops if "+p.onJob+" ends first")
	}
	parts = append(parts, "end your turn now; you are woken when it fires]")
	return strings.Join(parts, " · ")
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
