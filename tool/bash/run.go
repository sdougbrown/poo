package bash

import (
	"context"
	"errors"
	"time"

	"github.com/sdougbrown/poo/core"

	"github.com/sdougbrown/poo/safety/exec"
)

// result is what a command produced.
type result struct {
	// exitCode is the command's exit status, nil when the process was
	// killed by a signal.
	exitCode *int
	// signal is the signal that killed the process on its own (for
	// example "SIGKILL"), empty on normal exit, timeout, or cancellation.
	signal string
	// timedOut reports that the command hit its timeout.
	timedOut bool
	// cancelled reports that the run's context ended the command.
	cancelled bool
	// output is the captured prefix, truncated to the capture cap.
	output string
	// stderr is the captured diagnostics prefix.
	stderr string
	// tail is the rolling suffix from the command's actual end when the
	// capture overflowed, disjoint from output.
	tail string
	// stderrTail is the rolling diagnostics suffix when stderr overflowed.
	stderrTail string
	// totalChars is the whole stream's character count.
	totalChars int
	// stderrTotalChars is the whole diagnostics stream's character count.
	stderrTotalChars int
	// truncated reports that the capture cap dropped the middle of the
	// output.
	truncated bool
	// stdinIncomplete reports that the command exited without reading all
	// of the supplied input.
	stdinIncomplete bool
}

// stopped is the result of a command the context ended before it ran.
//
// There is no output and no return code: the command never wrote
// anything, and the model has to see that the call did not happen.
func stopped(err error) result {
	return result{
		timedOut:  errors.Is(err, context.DeadlineExceeded),
		cancelled: errors.Is(err, context.Canceled),
	}
}

// editorDefaults are the variables the child gets unless the operator's
// set map names them or a passthrough list claims the name: editors
// that do nothing. A command that opens one answers instead of waiting
// on a terminal the child does not have. Git confirming a commit
// message mid-rebase is the reported case. A headless harness never
// enters an interactive editor.
//
// The value is the shell's no-op builtin rather than the true binary:
// a command's PATH may lack one. The shell that runs the editor command
// always has the builtin.
var editorDefaults = map[string]string{
	"GIT_EDITOR": ":",
	"EDITOR":     ":",
	"VISUAL":     ":",
}

// childEnv builds the child's environment: the scrub and set rules, with
// the editor defaults added underneath. An operator's set name wins over
// one of these, so `tools.env.set: {EDITOR: vi}` is honored, and a name
// a passthrough list claims is left to the session, so `passthrough:
// [EDITOR]` gives the child the session's EDITOR rather than the
// no-op.
func (t *Tool) childEnv(base []string) []string {
	set := make(map[string]string, len(editorDefaults)+len(t.Scrub.Set))
	for name, value := range editorDefaults {
		set[name] = value
	}
	for name, value := range t.Scrub.Set {
		set[name] = value
	}
	for _, name := range t.Scrub.Passthrough {
		delete(set, name)
	}
	scrub := t.Scrub
	scrub.Set = set
	return ScrubEnv(base, scrub)
}

// run executes the command through the tool's executor and collects its
// output.
//
// The command gets a fresh shell, a null stdin and the scrubbed
// environment. Whatever the executor starts is stopped before the call
// returns, so no process outlives the call.
//
// A job runs under the session's own deadline, and the session's
// deadline is the job's timeout: the per-call timeout does not apply to
// a job, or a long command would never finish.
func (t *Tool) run(ctx context.Context, command string, args []string, input *string, env core.ToolEnv, timeout time.Duration) (result, error) {
	executor := t.Executor
	if executor == nil {
		executor = NewLocal()
	}

	runCtx := ctx
	if env.JobID == "" {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	buf := NewCappedBuffer(CaptureCap)
	errBuf := NewCappedBuffer(CaptureCap)
	if env.SetProgress != nil {
		env.SetProgress(buf.String)
	}
	// A context that has already ended runs nothing: a cancelled call
	// must not let the command write its side effects first.
	if err := runCtx.Err(); err != nil {
		return stopped(err), nil
	}
	argv := []string{"/bin/bash", "-c", command}
	if len(args) > 0 {
		argv = append(argv, "/bin/bash")
		argv = append(argv, args...)
	}
	proc, err := executor.Start(runCtx, exec.Command{
		Argv:   argv,
		Dir:    env.WorkingDir,
		Env:    t.childEnv(env.Env),
		Stdin:  input,
		Stderr: errBuf,
	}, buf)
	if err != nil {
		return result{}, err
	}

	code, waitErr := proc.Wait()

	res := result{
		output:           buf.String(),
		stderr:           errBuf.String(),
		tail:             buf.Tail(),
		stderrTail:       errBuf.Tail(),
		totalChars:       buf.TotalRunes(),
		stderrTotalChars: errBuf.TotalRunes(),
		truncated:        buf.Truncated() || errBuf.Truncated(),
		stdinIncomplete:  !proc.Stopped() && errors.Is(waitErr, exec.ErrStdinIncomplete),
	}
	// A command that was killed has no exit code, and the model has to
	// see that it failed.
	if code >= 0 {
		res.exitCode = &code
	}
	// Only a command the executor stopped was stopped by the run's
	// context: one that exited on its own keeps that outcome, however
	// long the teardown of what it left behind takes.
	if proc.Stopped() {
		switch {
		case errors.Is(runCtx.Err(), context.DeadlineExceeded):
			res.timedOut = true
		case errors.Is(runCtx.Err(), context.Canceled):
			res.cancelled = true
		}
	} else if code < 0 {
		if sp, ok := proc.(exec.SignaledProcess); ok {
			res.signal = sp.Signal()
		}
	}
	return res, nil
}
