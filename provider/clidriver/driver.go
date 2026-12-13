// Package clidriver runs a CLI agent as a subprocess and speaks
// newline-delimited JSON with it.
//
// This package is the generic half of a spike: a "cli provider" seam for
// poo, where the model's own CLI owns the agent loop and poo drives it a
// turn at a time. The driver knows nothing about any CLI's protocol. It
// owns what every scripted CLI provider shares — the process, its
// environment, the stdin writer, the stdout line reader, the stderr
// capture, the wait, and the cancellation — so an adapter above it
// translates its CLI's own events into poo's stream vocabulary and
// nothing else.
//
// The seam is deliberately small, because it is the part a conformance
// test can exercise against any scripted fake: a test that proves the
// driver's lifecycle (send, read, close, cancel, exit status) proves it
// for every CLI provider poo may grow, without a real CLI in the loop.
package clidriver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
)

// Line is one newline-delimited JSON line the CLI wrote to stdout.
type Line struct {
	// Raw is the line's bytes, without the trailing newline.
	Raw []byte
}

// Spec configures one CLI process.
type Spec struct {
	// Path is the executable to run.
	Path string
	// Args are the arguments, executable name excluded.
	Args []string
	// Env is the process's full environment. An empty slice inherits
	// the current process's environment.
	Env []string
	// Dir is the working directory. Empty inherits the caller's.
	Dir string
}

// Process is one running CLI.
//
// The methods are safe for concurrent use: a writer feeds stdin while a
// reader consumes stdout, and a third goroutine waits for the exit.
type Process struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	stdinMu sync.Mutex
	lines   chan Line
	stderr  *bytes.Buffer

	waitOnce sync.Once
	wait     chan error
	cancel   context.CancelFunc
}

// Start runs the spec's command and begins reading its stdout.
//
// The returned process dies when the caller closes stdin and the CLI
// exits, or when the context is cancelled, whichever comes first. A
// cancelled process is killed and its Wait reports the kill.
func Start(ctx context.Context, spec Spec) (*Process, error) {
	if spec.Path == "" {
		return nil, fmt.Errorf("clidriver: no executable")
	}
	runCtx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(runCtx, spec.Path, spec.Args...)
	if len(spec.Env) > 0 {
		cmd.Env = spec.Env
	} else {
		cmd.Env = os.Environ()
	}
	cmd.Dir = spec.Dir
	stderr := &bytes.Buffer{}
	cmd.Stderr = stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("clidriver: stdin: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("clidriver: stdout: %w", err)
	}

	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("clidriver: start %s: %w", spec.Path, err)
	}

	p := &Process{
		cmd:    cmd,
		stdin:  stdin,
		lines:  make(chan Line, 64),
		stderr: stderr,
		wait:   make(chan error, 1),
		cancel: cancel,
	}

	// Reader: one line per send, channel closed at EOF. The waiter
	// starts only after the reader is done, because Wait closes the
	// pipes: a wait that races the reader can lose the line the CLI
	// wrote last.
	scannerDone := make(chan struct{})
	go func() {
		defer close(scannerDone)
		defer close(p.lines)
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
		for scanner.Scan() {
			raw := scanner.Bytes()
			line := make([]byte, len(raw))
			copy(line, raw)
			select {
			case p.lines <- Line{Raw: line}:
			case <-runCtx.Done():
				return
			}
		}
	}()

	// Waiter: the exit status, delivered once.
	go func() {
		<-scannerDone
		err := cmd.Wait()
		p.waitOnce.Do(func() { p.wait <- err })
	}()
	return p, nil
}

// Lines returns the stream of stdout lines. The channel closes when the
// process's stdout closes.
func (p *Process) Lines() <-chan Line { return p.lines }

// Send writes one value as a JSON line to the process's stdin.
func (p *Process) Send(v any) error {
	p.stdinMu.Lock()
	defer p.stdinMu.Unlock()
	encoded, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("clidriver: encode: %w", err)
	}
	if _, err := p.stdin.Write(append(encoded, '\n')); err != nil {
		return fmt.Errorf("clidriver: stdin: %w", err)
	}
	return nil
}

// CloseStdin closes the process's stdin, telling a CLI that reads a
// fixed number of messages to run and exit.
func (p *Process) CloseStdin() error {
	p.stdinMu.Lock()
	defer p.stdinMu.Unlock()
	return p.stdin.Close()
}

// Stderr returns the stderr the process has written so far.
func (p *Process) Stderr() string {
	// The command writes into the buffer while the caller reads it; a
	// CLI that has exited no longer writes, and a running one's stderr
	// is only read for diagnostics.
	return p.stderr.String()
}

// Wait blocks until the process exits and returns its error. A process
// the caller cancelled reports the cancellation.
func (p *Process) Wait() error {
	return <-p.wait
}

// Cancel kills the process. Wait reports the kill afterwards.
func (p *Process) Cancel() { p.cancel() }
