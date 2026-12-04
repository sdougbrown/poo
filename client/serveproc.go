package client

import (
	"fmt"
	"io"
	"os"
	"os/exec"
)

// ServeSubcommand is the subcommand a door re-execs this binary as to run
// the server it speaks to.
const ServeSubcommand = "serve"

// Flusher is a stderr writer that holds a partial line: the server's last
// diagnostic may carry no newline, and the waiter flushes what it held once
// the process is waited, so no write races the hold.
type Flusher interface {
	Flush()
}

// StartServer starts the session's server process: this binary with the
// arguments a caller names — the serve subcommand when none do — its stderr
// going to the writer the caller holds, so the door's run loop draws the
// server's diagnostics instead of a plain terminal racing it.
//
// The returned wait flushes the writer when it can: the copy into it is
// done once Wait returns, so the line it held is final there, newline or
// not.
func StartServer(argv []string, stderr io.Writer) (io.WriteCloser, io.ReadCloser, func() error, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("finding the server: %w", err)
	}
	if len(argv) == 0 {
		argv = []string{ServeSubcommand}
	}
	cmd := exec.Command(exe, argv...)
	ownProcessGroup(cmd)
	cmd.Stderr = stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, nil, fmt.Errorf("starting %s: %w", exe, err)
	}
	wait := cmd.Wait
	return stdin, stdout, func() error {
		err := wait()
		if flusher, ok := stderr.(Flusher); ok {
			flusher.Flush()
		}
		return err
	}, nil
}
