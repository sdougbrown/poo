package bash

import (
	"context"
	"fmt"
	"os"
	osexec "os/exec"
	"path/filepath"
	"syscall"

	"github.com/sdougbrown/poo/safety/exec"
	"mvdan.cc/sh/v3/syntax"
)

// launchDetached rewrites a detached shell command and hands it to an
// executor that implements exec.Detacher.
func launchDetached(ctx context.Context, c exec.Command, stmt *syntax.Stmt, name string, detacher exec.Detacher) (result, error) {
	opts := exec.DetachedOptions{}
	if name == "setsid" {
		opts.Foreground = true
	} else {
		// stmt.Semicolon is the trailing '&' operator: slicing [:end] and
		// [end+1:] strips '&' so "exec nohup ..." runs in the foreground of
		// the Setsid shell, replacing bash -> nohup -> service in-place with
		// the same PID that cmd.Process.Pid reports.
		command := c.Argv[2]
		start := stmt.Cmd.(*syntax.CallExpr).Args[0].Pos().Offset()
		end := stmt.Semicolon.Offset()
		stdout, stderr := outputRedirects(stmt)
		merge := " "
		if !stderr {
			merge = " 2>&1 "
		}
		c.Argv[2] = command[:start] + "exec " + command[start:end] + merge + command[end+1:]
		if !stdout {
			opts.StdoutFile = "nohup.out"
		}
	}
	detached, err := detacher.LaunchDetached(ctx, c, opts)
	if err != nil {
		if ctx.Err() != nil {
			return stopped(ctx.Err()), nil
		}
		return result{}, err
	}
	if detached.Stderr != "" {
		return result{output: captureText(""), stderr: captureText(detached.Stderr)}, nil
	}
	code := detached.ExitCode
	return result{exitCode: &code, output: captureText(detached.Output), stderr: captureText("")}, nil
}

// LaunchDetached launches the command detached from the call's process
// group.
//
// A detached launch never inherits capture pipes: unset streams on an
// exec.Cmd use the null device, and Bash applies the caller's redirects.
func (l *Local) LaunchDetached(ctx context.Context, c exec.Command, opts exec.DetachedOptions) (exec.DetachedResult, error) {
	if opts.Foreground {
		// Run the original shell in the foreground. Tearing down its group
		// on exit could kill the child before it gets to call setsid(2).
		cmd := osexec.CommandContext(ctx, c.Argv[0], c.Argv[1:]...)
		cmd.Dir, cmd.Env = c.Dir, c.Env
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Run(); err != nil {
			return exec.DetachedResult{}, err
		}
		return exec.DetachedResult{}, nil
	}

	cmd := osexec.Command(c.Argv[0], c.Argv[1:]...)
	cmd.Dir, cmd.Env = c.Dir, c.Env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if opts.StdoutFile != "" {
		log, err := os.OpenFile(filepath.Join(c.Dir, opts.StdoutFile), os.O_CREATE|os.O_WRONLY|os.O_APPEND|syscall.O_NONBLOCK, 0600)
		if err != nil {
			return exec.DetachedResult{Stderr: err.Error()}, nil
		}
		defer log.Close()
		cmd.Stdout = log
	}
	if err := ctx.Err(); err != nil {
		return exec.DetachedResult{}, err
	}
	if err := cmd.Start(); err != nil {
		return exec.DetachedResult{}, err
	}
	output := fmt.Sprintf("Detached PID %d", cmd.Process.Pid)
	if opts.StdoutFile != "" {
		output += " (log: " + opts.StdoutFile + ")"
	}
	go cmd.Wait() // Reap without tying the service to the call's context.
	return exec.DetachedResult{Output: output}, nil
}

func outputRedirects(stmt *syntax.Stmt) (stdout, stderr bool) {
	for _, r := range stmt.Redirs {
		if r.N != nil {
			switch r.N.Value {
			case "1":
				stdout = true
			case "2":
				stderr = true
			}
			continue
		}
		switch r.Op {
		case syntax.RdrAll, syntax.AppAll:
			return true, true
		case syntax.RdrOut, syntax.AppOut, syntax.RdrClob, syntax.DplOut:
			stdout = true
		}
	}
	return stdout, stderr
}
