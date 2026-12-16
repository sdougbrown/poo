package bash

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/sdougbrown/poo/core"
)

// PersistentIdleTimeout is how long a session's persistent foreground
// shell may sit unused before it is closed.
const PersistentIdleTimeout = 10 * time.Minute

// shellKey identifies one live session instance's persistent shell.
// SessionInstance keeps a resumed session from inheriting the shell of
// the session it resumed, even when both carry the same session ID.
type shellKey struct {
	sessionID string
	instance  uint64
}

// sessionShell owns one live session instance's persistent shell. The
// channel sem serializes foreground calls; mu guards the fields.
type sessionShell struct {
	key         shellKey
	sem         chan struct{}
	mu          sync.Mutex
	proc        *shellProc
	dir         string
	generation  int
	scratch     string
	timer       *time.Timer
	idle        time.Duration
	closed      bool
	seq         uint64
	lastUsed    time.Time
	resetLocked bool
}

// shellProc is one generation of the persistent shell.
type shellProc struct {
	cmd    *osexec.Cmd
	stdin  *os.File
	marker *os.File
	reader *bufio.Reader
	nonce  string
	pid    int
	waitCh chan error
	closed atomic.Bool
}

// shellManager tracks the persistent shells of one bash tool instance.
type shellManager struct {
	mu     sync.Mutex
	shells map[shellKey]*sessionShell
}

func newShellManager() *shellManager {
	return &shellManager{shells: map[shellKey]*sessionShell{}}
}

func (t *Tool) persistentManager() *shellManager {
	return t.shells
}

func (t *Tool) idleDuration() time.Duration {
	if t.PersistentIdle > 0 {
		return t.PersistentIdle
	}
	return PersistentIdleTimeout
}

func (m *shellManager) getShell(key shellKey, idle time.Duration) *sessionShell {
	m.mu.Lock()
	defer m.mu.Unlock()
	sh, ok := m.shells[key]
	if !ok {
		sh = &sessionShell{key: key, generation: 1, idle: idle, sem: make(chan struct{}, 1)}
		m.shells[key] = sh
	}
	return sh
}

// CloseToolSession closes the persistent shell owned by one session
// instance. It implements core.ToolSessionCloser.
func (t *Tool) CloseToolSession(sessionID string, instance uint64) error {
	if t.shells == nil {
		return nil
	}
	return t.shells.closeKey(shellKey{sessionID: sessionID, instance: instance})
}

// CloseSession closes every persistent shell of one session, for a
// caller that owns tools outside a core session.
func (t *Tool) CloseSession(sessionID string) error {
	if t.shells == nil {
		return nil
	}
	return t.shells.closeSession(sessionID)
}

func (m *shellManager) closeSession(sessionID string) error {
	m.mu.Lock()
	var keys []shellKey
	for key := range m.shells {
		if key.sessionID == sessionID {
			keys = append(keys, key)
		}
	}
	m.mu.Unlock()
	for _, key := range keys {
		_ = m.closeKey(key)
	}
	return nil
}

func (m *shellManager) closeKey(key shellKey) error {
	m.mu.Lock()
	sh, ok := m.shells[key]
	if ok {
		delete(m.shells, key)
	}
	m.mu.Unlock()
	if !ok {
		return nil
	}
	// Wait for an active foreground call to observe its cancellation and
	// release the shell, then close it. The call's context is cancelled
	// during session close before this point.
	sh.sem <- struct{}{}
	defer func() { <-sh.sem }()
	sh.mu.Lock()
	defer sh.mu.Unlock()
	sh.closed = true
	if sh.timer != nil {
		sh.timer.Stop()
		sh.timer = nil
	}
	sh.closeProcLocked()
	if sh.scratch != "" {
		_ = os.RemoveAll(sh.scratch)
		sh.scratch = ""
	}
	return nil
}

// acquire reserves the shell for one call, honouring the caller's context
// while parallel calls wait in line.
func (sh *sessionShell) acquire(ctx context.Context) bool {
	select {
	case sh.sem <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (sh *sessionShell) release() { <-sh.sem }

// callPersistent runs one foreground command in the session's persistent
// shell. Calls are serialized per session instance. Timeout, cancellation,
// exit, idle expiry and framing loss reap the process group and increment
// the generation; the command is never retried automatically.
func (t *Tool) callPersistent(ctx context.Context, command string, env core.ToolEnv, timeout time.Duration, cap int) (core.ToolResult, error) {
	dir := env.WorkingDir
	if dir == "" {
		dir = "."
	}
	mgr := t.persistentManager()
	if mgr == nil {
		return core.ToolResult{Text: "bash: persistent mode requires bash.New", IsError: true}, nil
	}
	sh := mgr.getShell(shellKey{sessionID: env.SessionID, instance: env.SessionInstance}, t.idleDuration())
	if !sh.acquire(ctx) {
		return cancelledObservation(cap), nil
	}
	defer sh.release()

	sh.mu.Lock()
	if sh.closed {
		sh.mu.Unlock()
		return core.ToolResult{Text: "bash: the session's persistent shell is closed", IsError: true}, nil
	}
	sh.stopTimerLocked()
	expired := sh.proc != nil && time.Since(sh.lastUsed) >= sh.idle
	if expired {
		sh.loseStateLocked(dir)
	}
	sh.mu.Unlock()
	defer sh.armIdle()

	runCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	sh.mu.Lock()
	if sh.closed {
		sh.mu.Unlock()
		return core.ToolResult{Text: "bash: the session's persistent shell is closed", IsError: true}, nil
	}
	if sh.proc == nil {
		p, err := t.startPersistentProc(sh, env, dir)
		if err != nil {
			sh.mu.Unlock()
			return core.ToolResult{Text: fmt.Sprintf("bash: starting the persistent shell: %v", err), IsError: true}, nil
		}
		sh.proc = p
		sh.dir = dir
	}
	p := sh.proc
	gen := sh.generation
	sh.seq++
	base := fmt.Sprintf("call-%d", sh.seq)
	outPath := filepath.Join(sh.scratch, base+".out")
	errPath := filepath.Join(sh.scratch, base+".err")
	sh.mu.Unlock()
	defer os.Remove(outPath)
	defer os.Remove(errPath)

	// The marker runs through /bin/sh so aliases, functions and traps the
	// model defined in this shell cannot rewrite the framing write.
	block := fmt.Sprintf("{\n%s\n} </dev/null >%s 2>%s\n__poo_rc=$?\n/bin/sh -c 'printf \"\\036%%s\\037%%d\\037%%d\\037%%s\\037\\n\" \"$1\" \"$2\" \"$3\" \"$4\" >&3' poo-marker %s %d \"$__poo_rc\" \"$PWD\"\n",
		command, shellQuote(outPath), shellQuote(errPath), shellQuote(p.nonce), gen)

	writeCh := make(chan error, 1)
	go func() { _, err := io.WriteString(p.stdin, block); writeCh <- err }()
	readCh := make(chan markerResult, 1)
	go func() {
		line, err := p.readMarker()
		readCh <- markerResult{line: line, err: err}
	}()

	var marker markerResult
	var wroteErr error
	select {
	case marker = <-readCh:
	case wroteErr = <-writeCh:
		select {
		case marker = <-readCh:
		case <-runCtx.Done():
			marker.err = runCtx.Err()
		}
	case <-runCtx.Done():
		marker.err = runCtx.Err()
	}

	// A stopped or lost shell is always reaped; the model is told that
	// state was lost and that the command was not retried.
	if runCtx.Err() != nil || wroteErr != nil || marker.err != nil || marker.line == "" {
		timedOut := errors.Is(runCtx.Err(), context.DeadlineExceeded)
		sh.mu.Lock()
		sh.loseStateLocked(dir)
		genAfter, dirAfter := sh.generation, sh.dir
		sh.mu.Unlock()
		out, outTrunc := readBounded(outPath)
		errOut, _ := readBounded(errPath)
		obs := Observation{
			ExitCode:        codePtr(-1),
			TimedOut:        timedOut,
			Output:          out,
			Stderr:          errOut,
			Cap:             cap,
			Truncated:       outTrunc,
			ShellDir:        dirAfter,
			ShellGeneration: genAfter,
			ShellReset:      true,
		}
		text, structured := Envelope(obs)
		return core.ToolResult{Text: text, Structured: structured, IsError: true}, nil
	}

	frame, err := parseMarker(marker.line, p.nonce, gen)
	if err != nil {
		sh.mu.Lock()
		sh.loseStateLocked(dir)
		genAfter, dirAfter := sh.generation, sh.dir
		sh.mu.Unlock()
		out, outTrunc := readBounded(outPath)
		errOut, _ := readBounded(errPath)
		obs := Observation{
			ExitCode:        codePtr(-1),
			Output:          out,
			Stderr:          errOut,
			Cap:             cap,
			Truncated:       outTrunc,
			ShellDir:        dirAfter,
			ShellGeneration: genAfter,
			ShellReset:      true,
		}
		text, structured := Envelope(obs)
		return core.ToolResult{Text: text, Structured: structured, IsError: true}, nil
	}

	out, outTrunc := readBounded(outPath)
	errOut, errTrunc := readBounded(errPath)
	sh.mu.Lock()
	if frame.dir != "" {
		sh.dir = frame.dir
	}
	sh.lastUsed = time.Now()
	obs := Observation{
		ExitCode:        codePtr(frame.code),
		Output:          out,
		Stderr:          errOut,
		Cap:             cap,
		Truncated:       outTrunc || errTrunc,
		ShellDir:        sh.dir,
		ShellGeneration: sh.generation,
	}
	reset := sh.resetLocked
	sh.resetLocked = false
	sh.mu.Unlock()
	if expired || reset {
		obs.ShellReset = true
	}
	if reset {
		obs.HintOverride = "Persistent shell state was lost and reset to the working directory. Earlier aliases, functions, variables and directory changes are gone; the command was not retried."
	}
	text, structured := Envelope(obs)
	return core.ToolResult{Text: text, Structured: structured}, nil
}

func cancelledObservation(cap int) core.ToolResult {
	text, structured := Envelope(Observation{Cap: cap})
	return core.ToolResult{Text: text, Structured: structured, IsError: true}
}

type markerResult struct {
	line string
	err  error
}

type markerFrame struct {
	code int
	dir  string
}

func parseMarker(line, nonce string, generation int) (markerFrame, error) {
	payload := strings.TrimRight(line, "\r\n")
	prefix := "\x1e" + nonce + "\x1f"
	if !strings.HasPrefix(payload, prefix) {
		return markerFrame{}, fmt.Errorf("persistent shell marker has the wrong nonce")
	}
	parts := strings.Split(strings.TrimPrefix(payload, "\x1e"), "\x1f")
	if len(parts) != 5 {
		return markerFrame{}, fmt.Errorf("malformed persistent shell marker")
	}
	if parts[0] != nonce {
		return markerFrame{}, fmt.Errorf("persistent shell marker has the wrong nonce")
	}
	var gotGen, code int
	if _, err := fmt.Sscanf(parts[1], "%d", &gotGen); err != nil || gotGen != generation {
		return markerFrame{}, fmt.Errorf("persistent shell marker has the wrong generation")
	}
	if _, err := fmt.Sscanf(parts[2], "%d", &code); err != nil {
		return markerFrame{}, fmt.Errorf("malformed persistent shell status")
	}
	return markerFrame{code: code, dir: parts[3]}, nil
}

// markerLineMax bounds one marker line; a command writing to descriptor 3
// cannot make the parent buffer unbounded lines.
const markerLineMax = 8 << 10

// readMarker reads the marker line carrying this shell's nonce. Command
// output goes to per-call files, so the marker pipe carries only markers
// and writes a command makes to descriptor 3. Oversized lines are drained
// and discarded.
func (p *shellProc) readMarker() (string, error) {
	prefix := []byte("\x1e" + p.nonce + "\x1f")
	for {
		line, err := readLineBounded(p.reader, markerLineMax)
		if err != nil {
			return "", err
		}
		if len(line) >= len(prefix) && string(line[:len(prefix)]) == string(prefix) {
			return string(line), nil
		}
	}
}

func readLineBounded(r *bufio.Reader, max int) ([]byte, error) {
	var line []byte
	oversized := false
	for {
		chunk, err := r.ReadSlice('\n')
		if !oversized {
			if len(line)+len(chunk) > max {
				oversized = true
				line = nil
			} else {
				line = append(line, chunk...)
			}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if oversized {
			continue
		}
		return line, nil
	}
}

func (t *Tool) startPersistentProc(sh *sessionShell, env core.ToolEnv, dir string) (*shellProc, error) {
	if sh.scratch == "" {
		scratch, err := os.MkdirTemp("", "poo-persistent-shell-*")
		if err != nil {
			return nil, err
		}
		sh.scratch = scratch
	}
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	markerR, markerW, err := os.Pipe()
	if err != nil {
		stdinR.Close()
		stdinW.Close()
		return nil, err
	}
	devnull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		stdinR.Close()
		stdinW.Close()
		markerR.Close()
		markerW.Close()
		return nil, err
	}
	defer devnull.Close()
	cmd := osexec.Command("/bin/bash", "--noprofile", "--norc", "-s")
	cmd.Dir = dir
	cmd.Env = t.childEnv(env.Env)
	cmd.Stdin = stdinR
	cmd.Stdout = devnull
	cmd.Stderr = devnull
	cmd.ExtraFiles = []*os.File{markerW}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		stdinR.Close()
		stdinW.Close()
		markerR.Close()
		markerW.Close()
		return nil, err
	}
	stdinR.Close()
	markerW.Close()
	nonce, err := newNonce()
	if err != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
		stdinW.Close()
		markerR.Close()
		return nil, err
	}
	p := &shellProc{
		cmd:    cmd,
		stdin:  stdinW,
		marker: markerR,
		reader: bufio.NewReaderSize(markerR, markerLineMax),
		nonce:  nonce,
		pid:    cmd.Process.Pid,
		waitCh: make(chan error, 1),
	}
	go func() { p.waitCh <- cmd.Wait() }()
	return p, nil
}

func newNonce() (string, error) {
	f, err := os.Open("/dev/urandom")
	if err != nil {
		return "", err
	}
	defer f.Close()
	b := make([]byte, 8)
	if _, err := io.ReadFull(f, b); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", b), nil
}

func (sh *sessionShell) armIdle() {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if sh.timer != nil {
		sh.timer.Stop()
		sh.timer = nil
	}
	if sh.closed || sh.proc == nil || sh.idle <= 0 {
		return
	}
	sh.timer = time.AfterFunc(sh.idle, func() {
		select {
		case sh.sem <- struct{}{}:
			defer func() { <-sh.sem }()
		default:
			return
		}
		sh.mu.Lock()
		defer sh.mu.Unlock()
		if sh.closed || sh.proc == nil || sh.lastUsed.IsZero() || time.Since(sh.lastUsed) < sh.idle {
			return
		}
		sh.loseStateLocked(sh.dir)
		if sh.scratch != "" {
			_ = os.RemoveAll(sh.scratch)
			sh.scratch = ""
		}
	})
}

func (sh *sessionShell) stopTimerLocked() {
	if sh.timer != nil {
		sh.timer.Stop()
		sh.timer = nil
	}
}

// loseStateLocked reaps the current generation and marks the next call
// to report the lost state. The next shell starts in the working
// directory of that call.
func (sh *sessionShell) loseStateLocked(dir string) {
	sh.closeProcLocked()
	sh.generation++
	sh.dir = dir
	sh.resetLocked = true
	sh.lastUsed = time.Time{}
}

func (sh *sessionShell) closeProcLocked() int {
	p := sh.proc
	sh.proc = nil
	if p == nil {
		return -1
	}
	if p.closed.Swap(true) {
		return -1
	}
	pid := p.pid
	_ = p.stdin.Close()
	_ = p.marker.Close()
	if pid > 0 {
		_ = syscall.Kill(-pid, syscall.SIGTERM)
		deadline := time.Now().Add(KillGrace)
		for time.Now().Before(deadline) {
			if syscall.Kill(-pid, syscall.Signal(0)) != nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if syscall.Kill(-pid, syscall.Signal(0)) == nil {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
	}
	code := -1
	select {
	case <-p.waitCh:
		code = exitStatus(p.cmd)
	case <-time.After(KillGrace):
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		select {
		case <-p.waitCh:
			code = exitStatus(p.cmd)
		default:
		}
	}
	return code
}

func exitStatus(cmd *osexec.Cmd) int {
	if cmd == nil || cmd.ProcessState == nil {
		return -1
	}
	return cmd.ProcessState.ExitCode()
}

// readBounded reads the captured prefix of a per-call output file
// through a CappedBuffer, so memory stays bounded even when the command
// wrote far past the capture cap.
func readBounded(path string) (string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	buf := NewCappedBuffer(CaptureCap)
	_, _ = io.Copy(buf, f)
	return buf.String(), buf.Truncated()
}

func codePtr(code int) *int {
	if code < 0 {
		return nil
	}
	return &code
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
