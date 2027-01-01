package bash

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	"mvdan.cc/sh/v3/syntax"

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
	detachedReceipt string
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
func stopped(ctx context.Context) result {
	timedOut := errors.Is(context.Cause(ctx), context.DeadlineExceeded)
	return result{
		timedOut:  timedOut,
		cancelled: !timedOut && errors.Is(ctx.Err(), context.Canceled),
		output:    captureText(""),
		stderr:    captureText(""),
	}
}

// childEnv builds the child's environment: the scrub and set rules,
// with the editor defaults added underneath.
func (t *Tool) childEnv(base []string) []string {
	return exec.ChildEnvironment(base, t.Scrub)
}

// WorkspaceChildEnv builds the final permitted child environment for a
// remote workspace call. It applies the workspace preset once, then the
// tool's own scrub and editor defaults.
func (t *Tool) WorkspaceChildEnv(base []string, set map[string]string) []string {
	if base == nil {
		base = []string{}
	}
	if len(set) > 0 {
		base = exec.ScrubEnv(base, exec.Scrub{Set: set})
	}
	return t.childEnv(base)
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
	executor := t.executor()

	runCtx := ctx
	if env.JobID == "" && !env.Service {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	// A context that has already ended runs nothing: a cancelled call
	// must not let the command write its side effects first.
	if runCtx.Err() != nil {
		return stopped(runCtx), nil
	}
	childEnv := env.Env
	if !env.FinalEnv {
		childEnv = t.childEnv(env.Env)
	}
	c := exec.Command{
		Argv: exec.BashCall(command, args),
		Dir:  env.WorkingDir,
		Env:  childEnv,
	}
	if !env.DisableBackgroundShorthand {
		if _, name, _ := backgroundStatement(command); name == "setsid" {
			if !t.detachSupported() {
				return result{}, core.InvalidArgsf("%s", core.ErrDetachUnsupported)
			}
			detacher, ok := executor.(exec.Detacher)
			if !ok {
				return result{
					output: captureText(""),
					stderr: captureText("bash: setsid requires the local executor; use nohup CMD >./name.log 2>&1 & for a contained service"),
				}, nil
			}
			return launchDetached(runCtx, c, detacher)
		}
	}
	if env.Service {
		if starter, ok := executor.(exec.ServiceStarter); ok {
			return runService(runCtx, c, starter, env)
		}
		return runContainedService(runCtx, c, executor, env)
	}
	spill := !env.RestrictRead && executor.Name() == "local"
	buf := newCommandCapture(spill)
	errBuf := newCommandCapture(spill)
	if env.SetProgress != nil {
		env.SetProgress(buf.String)
	}
	if env.SetInspect != nil {
		env.SetInspect("", InspectStreams(buf.CappedBuffer, errBuf.CappedBuffer))
	}
	c.Stdin, c.Stderr = input, errBuf
	proc, err := executor.Start(runCtx, c, buf)
	if err != nil {
		buf.finish(false)
		errBuf.finish(false)
		return result{}, err
	}

	code, waitErr := proc.Wait()
	return processResult(runCtx, proc, buf, errBuf, code, waitErr), nil
}

func processResult(runCtx context.Context, proc exec.Process, buf, errBuf *commandCapture, code int, waitErr error) result {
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
		case errors.Is(context.Cause(runCtx), context.DeadlineExceeded):
			res.timedOut = true
		case errors.Is(runCtx.Err(), context.Canceled):
			res.cancelled = true
		}
	} else if code < 0 {
		if sp, ok := proc.(exec.SignaledProcess); ok {
			res.signal = sp.Signal()
		}
	}
	return res
}

// serviceCommand is a parsed foreground nohup service command.
type serviceCommand struct {
	command    string
	stmt       *syntax.Stmt
	start, end uint
	lead       uint
	stdout     bool
	stderr     bool
}

// parseServiceCommand recognizes the single foreground nohup service shape.
func parseServiceCommand(command string) (*serviceCommand, error) {
	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(command), "")
	if err != nil || len(file.Stmts) != 1 {
		return nil, core.InvalidArgsf("bash: expected a single nohup service")
	}
	stmt := file.Stmts[0]
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Args) == 0 || call.Args[0].Lit() != "nohup" || stmt.Background {
		return nil, core.InvalidArgsf("bash: expected a foreground nohup command")
	}
	stdout, stderr := outputRedirects(stmt)
	return &serviceCommand{
		command: command,
		stmt:    stmt,
		start:   call.Args[0].Pos().Offset(),
		end:     serviceMergeOffset(stmt, call),
		lead:    serviceLeadOffset(stmt, call),
		stdout:  stdout,
		stderr:  stderr,
	}, nil
}

// serviceLeadOffset returns the offset of the earliest token of the command:
// a leading redirection or assignment executes before the nohup word.
func serviceLeadOffset(stmt *syntax.Stmt, call *syntax.CallExpr) uint {
	lead := call.Args[0].Pos().Offset()
	for _, assign := range call.Assigns {
		if off := assign.Pos().Offset(); off < lead {
			lead = off
		}
	}
	for _, r := range stmt.Redirs {
		if off := r.Pos().Offset(); off < lead {
			lead = off
		}
	}
	return lead
}

// rewrite replaces the shell with the service command, keeping the caller's
// redirections and optional end-of-command text after the added suffix.
// A generated stdout redirect is established before every caller redirect,
// leading or trailing, so a descriptor duplication sees the default log the
// way a local service's inherited stdout does, while the caller's redirects
// keep their relative order and explicit destinations.
func (s *serviceCommand) rewrite(prefix, stdoutRedirect string) string {
	suffix := ""
	if !s.stderr {
		suffix = " 2>&1"
	}
	if stdoutRedirect == "" {
		return s.command[:s.start] + prefix + s.command[s.start:s.end] + suffix + s.command[s.end:]
	}
	return s.command[:s.lead] + stdoutRedirect + " " + s.command[s.lead:s.start] + prefix + s.command[s.start:s.end] + suffix + s.command[s.end:]
}

func serviceLogStartOffset(dir, path string) int64 {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return 0
	}
	defer root.Close()
	info, err := root.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return 0
	}
	return info.Size()
}

// Replace the shell in-place so the service keeps the PID named by Detach.
func runService(ctx context.Context, c exec.Command, starter exec.ServiceStarter, env core.ToolEnv) (result, error) {
	service, err := parseServiceCommand(c.Argv[2])
	if err != nil {
		return result{}, err
	}
	opts := exec.ServiceOptions{}
	if !service.stdout {
		opts.StdoutFile = "nohup.out"
	}
	c.Argv[2] = service.rewrite(serviceExecPrefix, "")
	_, local := starter.(*Local)
	inspect := local && env.SetInspect != nil && !env.RestrictRead
	log, startOffset := opts.StdoutFile, int64(0)
	if inspect && log == "" {
		log, startOffset = serviceLogRedirect(c.Dir, service.stmt)
	}
	proc, err := starter.StartService(ctx, c, opts)
	if err != nil {
		return result{}, err
	}
	if inspect && log != "" {
		if opts.StdoutFile != "" {
			startOffset = proc.(*localServiceProcess).startOffset
		}
		env.SetInspect(log, func(limit int) (string, int64) { return serviceLogTail(c.Dir, log, startOffset, limit) })
	}
	if env.SetDetach != nil {
		env.SetDetach(proc.Detach)
	}
	code, waitErr := proc.Wait()
	if errors.Is(waitErr, exec.ErrProcessDetached) {
		return result{detachedReceipt: proc.DetachedReceipt()}, core.ErrJobDetached
	}
	res := processResult(ctx, proc, captureText(""), captureText(""), code, waitErr)
	if opts.StdoutFile != "" && !proc.Stopped() && (res.exitCode == nil || *res.exitCode != 0) {
		res.stderr = captureText("Service log: " + opts.StdoutFile)
	}
	return res, nil
}

// runContainedService runs a service through a containment-capable executor
// that does not implement ServiceStarter. The same normalization, default
// log and no-input rule apply, and there is no detach path: the call's
// context owns the service and its containment boundary until teardown.
func runContainedService(ctx context.Context, c exec.Command, executor exec.Executor, env core.ToolEnv) (result, error) {
	service, err := parseServiceCommand(c.Argv[2])
	if err != nil {
		return result{}, err
	}
	stdoutRedirect := ""
	log, startOffset := "", int64(0)
	if !service.stdout {
		stdoutRedirect = ">>nohup.out"
		log = "nohup.out"
		startOffset = serviceLogStartOffset(c.Dir, log)
	} else if env.SetInspect != nil && !env.RestrictRead {
		log, startOffset = serviceLogRedirect(c.Dir, service.stmt)
	}
	c.Argv[2] = service.rewrite(serviceExecPrefix, stdoutRedirect)
	c.Stdin = nil
	if env.SetInspect != nil && !env.RestrictRead && log != "" {
		env.SetInspect(log, func(limit int) (string, int64) { return serviceLogTail(c.Dir, log, startOffset, limit) })
	}
	buf := newCommandCapture(false)
	errBuf := newCommandCapture(false)
	proc, err := executor.Start(ctx, c, buf)
	if err != nil {
		buf.finish(false)
		errBuf.finish(false)
		return result{}, err
	}
	code, waitErr := proc.Wait()
	res := processResult(ctx, proc, buf, errBuf, code, waitErr)
	if !service.stdout && !proc.Stopped() && (res.exitCode == nil || *res.exitCode != 0) {
		res.stderr = captureText("Service log: nohup.out")
	}
	return res, nil
}

// serviceMergeOffset returns the byte offset right after the command and its
// redirections (before any terminator, trailing comment, or heredoc body).
func serviceMergeOffset(stmt *syntax.Stmt, call *syntax.CallExpr) uint {
	end := call.End().Offset()
	for _, r := range stmt.Redirs {
		pos := r.End()
		if r.Hdoc != nil {
			pos = r.Word.End()
		}
		if off := pos.Offset(); off > end {
			end = off
		}
	}
	return end
}
