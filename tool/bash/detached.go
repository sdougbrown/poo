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

// Detached launches never inherit capture pipes. Unset streams on an
// exec.Cmd use the null device, and Bash applies the caller's redirects.
func (l *Local) launchDetached(ctx context.Context, c exec.Command, stmt *syntax.Stmt, name string) (result, error) {
	code := 0
	if name == "setsid" {
		// Run the original shell in the foreground. Tearing down its group
		// on exit could kill the child before it gets to call setsid(2).
		cmd := osexec.CommandContext(ctx, c.Argv[0], c.Argv[1:]...)
		cmd.Dir, cmd.Env = c.Dir, c.Env
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Run(); err != nil {
			if ctx.Err() != nil {
				return stopped(ctx.Err()), nil
			}
			return result{}, err
		}
		return result{exitCode: &code}, nil
	}

	// exec keeps the reported PID through Bash, nohup and the service.
	// Replace only the parsed operator, leaving quoting and args to Bash.
	command := c.Argv[2]
	start := stmt.Cmd.(*syntax.CallExpr).Args[0].Pos().Offset()
	end := stmt.Semicolon.Offset()
	stdout, stderr := outputRedirects(stmt)
	merge := " "
	if !stderr {
		merge = " 2>&1 "
	}
	c.Argv[2] = command[:start] + "exec " + command[start:end] + merge + command[end+1:]
	cmd := osexec.Command(c.Argv[0], c.Argv[1:]...)
	cmd.Dir, cmd.Env = c.Dir, c.Env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if !stdout {
		log, err := os.OpenFile(filepath.Join(c.Dir, "nohup.out"), os.O_CREATE|os.O_WRONLY|os.O_APPEND|syscall.O_NONBLOCK, 0600)
		if err != nil {
			return result{stderr: err.Error()}, nil
		}
		defer log.Close()
		cmd.Stdout = log
	}
	if err := ctx.Err(); err != nil {
		return stopped(err), nil
	}
	if err := cmd.Start(); err != nil {
		return result{}, err
	}
	output := fmt.Sprintf("Detached PID %d", cmd.Process.Pid)
	if !stdout {
		output += " (log: nohup.out)"
	}
	go cmd.Wait() // Reap without tying the service to the call's context.
	return result{exitCode: &code, output: output}, nil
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
