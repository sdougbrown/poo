package bash

import (
	"context"
	"errors"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/sdougbrown/poo/safety/exec"
	"mvdan.cc/sh/v3/syntax"
)

// Bash owns explicit redirects. Only report a literal stdout destination;
// never evaluate shell expansions a second time to discover the path.
func serviceLogRedirect(stmt *syntax.Stmt) string {
	var path string
	for _, r := range stmt.Redirs {
		if r.N != nil && r.N.Value != "1" {
			continue
		}
		switch r.Op {
		case syntax.RdrOut, syntax.AppOut, syntax.RdrClob, syntax.RdrAll, syntax.AppAll:
			path = r.Word.Lit()
		case syntax.DplOut:
			path = ""
		}
	}
	if !filepath.IsLocal(path) || strings.ContainsAny(path, "*?[{~\\") {
		return ""
	}
	return path
}

func serviceLogTail(dir, path string, limit int) (string, int64) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", 0
	}
	defer root.Close()
	// A path can be replaced while the service runs. Stay beneath the
	// working directory and never block on a FIFO or follow a link.
	f, err := root.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", 0
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", 0
	}
	size := info.Size()
	buf := make([]byte, min(size, int64(limit)))
	n, _ := f.ReadAt(buf, size-int64(len(buf)))
	return string(buf[:n]), size
}

type serviceState uint8

const (
	serviceRunning serviceState = iota
	serviceExiting
	serviceKilled
	serviceDetached
)

type localServiceProcess struct {
	ctx        context.Context
	cmd        *osexec.Cmd
	pgid       int
	stdoutFile string
	mu         sync.Mutex
	state      serviceState
	receipt    string
	detachedCh chan struct{}
	finished   chan struct{}
	waitedCh   chan struct{}
	reaped     bool
	waitErr    error
}

// StartService contains the new session until a successful Detach. The
// leader is reaped even if the owner has already stopped waiting for it.
func (*Local) StartService(ctx context.Context, c exec.Command, opts exec.ServiceOptions) (exec.ServiceProcess, error) {
	cmd, err := startSetsidCmd(ctx, c, opts.StdoutFile)
	if err != nil {
		return nil, err
	}
	p := &localServiceProcess{ctx: ctx, cmd: cmd, pgid: cmd.Process.Pid, stdoutFile: opts.StdoutFile,
		detachedCh: make(chan struct{}), finished: make(chan struct{}), waitedCh: make(chan struct{})}
	go func() {
		err := cmd.Wait()
		p.mu.Lock()
		p.reaped, p.waitErr = true, err
		teardown := p.state == serviceRunning
		if teardown {
			p.state = serviceExiting
		}
		p.mu.Unlock()
		close(p.waitedCh)
		if teardown {
			terminateGroup(p.pgid)
			close(p.finished)
		}
	}()
	go func() {
		select {
		case <-ctx.Done():
			p.Kill()
		case <-p.finished:
		case <-p.detachedCh:
		}
	}()
	return p, nil
}

// Only the winner tears down the group. Never hold mu across teardown:
// the reaper must be free to publish the exit status during a kill.
func (p *localServiceProcess) Kill() {
	p.mu.Lock()
	if p.state != serviceRunning {
		p.mu.Unlock()
		return
	}
	p.state = serviceKilled
	p.mu.Unlock()
	terminateGroup(p.pgid)
	<-p.waitedCh
	close(p.finished)
}

func (p *localServiceProcess) Stopped() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.state == serviceKilled
}
func (p *localServiceProcess) Wait() (int, error) {
	select {
	case <-p.finished:
		return exitCode(p.cmd), p.waitErr
	case <-p.detachedCh:
		return 0, exec.ErrProcessDetached
	}
}
func (p *localServiceProcess) Signal() string {
	select {
	case <-p.finished:
		return exec.WaitSignal(p.cmd.ProcessState)
	default:
		return ""
	}
}

func (p *localServiceProcess) Detach(onCommit func(string) error) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	// Wait may have reaped the leader before the reaper could acquire mu.
	// The session leader's PID is the process group ID.
	if p.state != serviceRunning || p.reaped || syscall.Kill(p.pgid, 0) != nil {
		return "", errors.New("bash: service is no longer running")
	}
	if err := p.ctx.Err(); err != nil {
		return "", err
	}
	receipt := detachedReceipt(p.pgid, p.stdoutFile)
	if err := onCommit(receipt); err != nil {
		return "", err
	}
	p.state, p.receipt = serviceDetached, receipt
	close(p.detachedCh)
	return receipt, nil
}
func (p *localServiceProcess) DetachedReceipt() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.receipt
}
