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
	cancelled      bool
	output, stderr *commandCapture
	// stdinIncomplete reports that the command exited without reading all
	// of the supplied input.
	stdinIncomplete bool
}

// captureText wraps a static message in a non-spilling capture.
func captureText(s string) *commandCapture {
	c := newCommandCapture(false)
	if s != "" {
		_, _ = c.Write([]byte(s))
	}
	return c
}

// stopped is the result of a command the context ended before it ran.
//
// There is no output and no return code: the command never wrote
// anything, and the model has to see that the call did not happen.
func stopped(err error) result {
	return result{
		timedOut:  errors.Is(err, context.DeadlineExceeded),
		cancelled: errors.Is(err, context.Canceled),
		output:    captureText(""),
		stderr:    captureText(""),
	}
}

// childEnv builds the child's environment: the scrub and set rules,
// with the editor defaults added underneath.
func (t *Tool) childEnv(base []string) []string {
	return exec.ChildEnvironment(base, t.Scrub)
}

// run executes the command through the tool's executor and collects its
// output.
//
// Only an explicit detached launch can outlive the local call.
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
	c := exec.Command{
		Argv: argv,
		Dir:  env.WorkingDir,
		Env:  t.childEnv(env.Env),
	}
	if stmt, detached, _ := backgroundStatement(command); detached != "" {
		detacher, ok := executor.(exec.Detacher)
		if !ok {
			return result{
				output: captureText(""),
				stderr: captureText("bash: detached services require the local executor; use a session job for bounded work"),
			}, nil
		}
		return launchDetached(runCtx, c, stmt, detached, detacher)
	}
	spill := !env.RestrictRead && executor.Name() == "local"
	buf := newCommandCapture(spill)
	errBuf := newCommandCapture(spill)
	if env.SetProgress != nil {
		env.SetProgress(buf.String)
	}
	c.Stdin, c.Stderr = input, errBuf
	proc, err := executor.Start(runCtx, c, buf)
	if err != nil {
		buf.finish(false)
		errBuf.finish(false)
		return result{}, err
	}

	code, waitErr := proc.Wait()

	res := result{
		output:          buf,
		stderr:          errBuf,
		stdinIncomplete: !proc.Stopped() && errors.Is(waitErr, exec.ErrStdinIncomplete),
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
