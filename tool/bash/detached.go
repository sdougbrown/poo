package bash

import (
	"context"
	"errors"
	"fmt"
	"os"
	osexec "os/exec"
	"path/filepath"
	"syscall"

	"github.com/sdougbrown/poo/safety/exec"
	"mvdan.cc/sh/v3/syntax"
)

// setsid runs the original shell in the foreground so it can start a new session.
func launchDetached(ctx context.Context, c exec.Command, detacher exec.Detacher) (result, error) {
	opts := exec.DetachedOptions{Foreground: true}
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
		if len(c.Argv) == 0 {
			return exec.DetachedResult{}, errors.New("bash: the command has no arguments")
		}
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

	cmd, _, err := startSetsidCmd(ctx, c, opts.StdoutFile)
	if err != nil {
		var pathErr *os.PathError
		if errors.As(err, &pathErr) && pathErr.Op == "open" {
			return exec.DetachedResult{Stderr: err.Error()}, nil
		}
		return exec.DetachedResult{}, err
	}
	go cmd.Wait()
	return exec.DetachedResult{Output: detachedReceipt(cmd.Process.Pid, opts.StdoutFile)}, nil
}

func detachedReceipt(pid int, stdoutFile string) string {
	output := fmt.Sprintf("Detached PID %d", pid)
	if stdoutFile != "" {
		output += " (log: " + stdoutFile + ")"
	}
	return output
}

// Unset streams use the null device: neither launch can inherit a capture pipe.
func startSetsidCmd(ctx context.Context, c exec.Command, stdoutFile string) (*osexec.Cmd, int64, error) {
	if len(c.Argv) == 0 {
		return nil, 0, errors.New("bash: the command has no arguments")
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	var startOffset int64
	cmd := osexec.Command(c.Argv[0], c.Argv[1:]...)
	cmd.Dir, cmd.Env = c.Dir, c.Env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if stdoutFile != "" {
		path := stdoutFile
		if !filepath.IsAbs(path) {
			path = filepath.Join(c.Dir, path)
		}
		log, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND|syscall.O_NONBLOCK, 0600)
		if err != nil {
			return nil, 0, err
		}
		defer log.Close()
		info, err := log.Stat()
		if err != nil {
			return nil, 0, err
		}
		startOffset = info.Size()
		cmd.Stdout = log
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if err := cmd.Start(); err != nil {
		return nil, 0, err
	}
	return cmd, startOffset, nil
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
