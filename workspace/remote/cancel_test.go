//go:build linux

package remote_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/pootest"
	"github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/tool/bash"
	"github.com/sdougbrown/poo/workspace/host"
	"github.com/sdougbrown/poo/workspace/protocol"
	"github.com/sdougbrown/poo/workspace/remote"
)

const remoteDetachUnsupportedMessage = "detach isn't supported by this workspace's executor"

// The controlled Unix helper fixture: a parent -> child -> grandchild chain
// with a separate-session grandchild and a TERM-resistant ordinary child.
// It publishes complete readiness only after descendants and partial output
// exist, then blocks on a FIFO.
const remoteHelperScript = `#!/bin/sh
set -u
role=$1
dir=$2
case "$role" in
parent)
  printf '%s\n' "$$" > "$dir/parent.pid"
  readlink /proc/self/ns/pid > "$dir/ns"
  sh "$0" child "$dir" &
  sh "$0" term "$dir" &
  IFS= read -r _ < "$dir/term.fifo"
  IFS= read -r _ < "$dir/child.fifo"
  printf 'partial output before ready\n'
  printf 'ready parent=%s term=%s child=%s grandchild=%s\n' "$$" "$(cat "$dir/term.pid")" "$(cat "$dir/child.pid")" "$(cat "$dir/grandchild.pid")" > "$dir/ready.tmp"
  mv "$dir/ready.tmp" "$dir/ready"
  IFS= read -r _ < "$dir/release.fifo"
  ;;
term)
  trap '' TERM
  printf '%s\n' "$$" > "$dir/term.pid"
  printf 'ready\n' > "$dir/term.fifo"
  exec sleep 300
  ;;
child)
  printf '%s\n' "$$" > "$dir/child.pid"
  setsid sh "$0" grandchild "$dir" < /dev/null > /dev/null 2>&1 &
  wait
  ;;
grandchild)
  trap '' TERM
  printf '%s\n' "$$" > "$dir/grandchild.pid"
  printf 'ready\n' > "$dir/child.fifo"
  exec sleep 300
  ;;
esac
`

func writeRemoteHelper(t *testing.T, root string) {
	t.Helper()
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatalf("creating helper directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "helper.sh"), []byte(remoteHelperScript), 0o700); err != nil {
		t.Fatalf("writing remote helper: %v", err)
	}
	for _, name := range []string{"term.fifo", "child.fifo", "release.fifo"} {
		if err := syscall.Mkfifo(filepath.Join(root, name), 0o600); err != nil {
			t.Fatalf("creating FIFO %s: %v", name, err)
		}
	}
}

func writeRemoteCleverHelper(t *testing.T, root string) {
	t.Helper()
	const script = `#!/bin/sh
readlink /proc/self/ns/pid > clever.ns
setsid sh -c 'printf "%s\n" "$$" > clever.pid; printf ready > clever.fifo; exec sleep 300' < /dev/null > /dev/null 2>&1 &
IFS= read -r _ < clever.fifo
IFS= read -r _ < release.fifo
`
	if err := os.WriteFile(filepath.Join(root, "clever.sh"), []byte(script), 0o700); err != nil {
		t.Fatalf("writing clever launch helper: %v", err)
	}
	for _, name := range []string{"clever.fifo", "release.fifo"} {
		if err := syscall.Mkfifo(filepath.Join(root, name), 0o600); err != nil {
			t.Fatalf("creating clever FIFO %s: %v", name, err)
		}
	}
}

type remoteReadyRecord struct {
	parent     int
	term       int
	child      int
	grandchild int
}

func parseRemoteReadyRecord(text string) (remoteReadyRecord, error) {
	fields := strings.Fields(strings.TrimSpace(text))
	if len(fields) != 5 || fields[0] != "ready" {
		return remoteReadyRecord{}, fmt.Errorf("malformed readiness record %q", text)
	}
	values := map[string]int{}
	for _, field := range fields[1:] {
		key, value, ok := strings.Cut(field, "=")
		if !ok {
			return remoteReadyRecord{}, fmt.Errorf("malformed readiness field %q", field)
		}
		number, err := strconv.Atoi(value)
		if err != nil || number <= 0 {
			return remoteReadyRecord{}, fmt.Errorf("malformed readiness PID %q", field)
		}
		values[key] = number
	}
	rec := remoteReadyRecord{parent: values["parent"], term: values["term"], child: values["child"], grandchild: values["grandchild"]}
	if rec.parent == 0 || rec.term == 0 || rec.child == 0 || rec.grandchild == 0 {
		return remoteReadyRecord{}, fmt.Errorf("incomplete readiness record %q", text)
	}
	return rec, nil
}

func awaitRemoteReadyRecord(t *testing.T, root string) remoteReadyRecord {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		if raw, err := os.ReadFile(filepath.Join(root, "ready")); err == nil {
			if rec, err := parseRemoteReadyRecord(string(raw)); err == nil {
				return rec
			}
		}
		if time.Now().After(deadline) {
			raw, err := os.ReadFile(filepath.Join(root, "ready"))
			t.Fatalf("helper readiness record %s is not complete within 15s: read %q (%v)", filepath.Join(root, "ready"), raw, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type remoteProcToken struct {
	pid   int
	start string
	ppid  int
	pgrp  int
	sid   int
}

func readRemoteProcToken(pid int) (remoteProcToken, bool, string) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return remoteProcToken{}, false, err.Error()
	}
	text := string(data)
	closeIdx := strings.LastIndexByte(text, ')')
	if closeIdx < 0 || closeIdx+2 >= len(text) {
		return remoteProcToken{}, false, "malformed stat"
	}
	fields := strings.Fields(text[closeIdx+2:])
	if len(fields) < 20 {
		return remoteProcToken{}, false, "short stat"
	}
	if fields[0] == "Z" || fields[0] == "X" {
		return remoteProcToken{}, false, "state=" + fields[0]
	}
	ppid, err1 := strconv.Atoi(fields[1])
	pgrp, err2 := strconv.Atoi(fields[2])
	sid, err3 := strconv.Atoi(fields[3])
	if err1 != nil || err2 != nil || err3 != nil {
		return remoteProcToken{}, false, "malformed ids"
	}
	return remoteProcToken{pid: pid, start: fields[19], ppid: ppid, pgrp: pgrp, sid: sid}, true, string(fields[0])
}

func remoteTokenLive(tok remoteProcToken) bool {
	current, ok, _ := readRemoteProcToken(tok.pid)
	if !ok {
		return false
	}
	return current.start == tok.start
}

func waitRemoteTokensGone(t *testing.T, tokens map[string]remoteProcToken) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		live := ""
		for name, tok := range tokens {
			if remoteTokenLive(tok) {
				live += fmt.Sprintf(" %s=%d", name, tok.pid)
			}
		}
		if live == "" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("descendants still live after 15s:%s", live)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type remoteTokenCleanup struct {
	mu     sync.Mutex
	tokens map[string]remoteProcToken
}

func registerRemoteTokenCleanup(t *testing.T) *remoteTokenCleanup {
	t.Helper()
	cleanup := &remoteTokenCleanup{tokens: map[string]remoteProcToken{}}
	t.Cleanup(cleanup.kill)
	return cleanup
}

func (c *remoteTokenCleanup) add(name string, tok remoteProcToken) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tokens[name] = tok
}

func (c *remoteTokenCleanup) kill() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, tok := range c.tokens {
		if remoteTokenLive(tok) {
			_ = syscall.Kill(tok.pid, syscall.SIGKILL)
		}
	}
}

func lookupRemoteNamespaceToken(ns string, nsPID int) (remoteProcToken, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return remoteProcToken{}, fmt.Errorf("reading /proc: %w", err)
	}
	wantNS := strconv.Itoa(nsPID)
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		link, err := os.Readlink(fmt.Sprintf("/proc/%d/ns/pid", pid))
		if err != nil || link != ns {
			continue
		}
		raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(raw), "\n") {
			if !strings.HasPrefix(line, "NSpid:") {
				continue
			}
			fields := strings.Fields(line)
			if len(fields) >= 2 && fields[len(fields)-1] == wantNS {
				token, ok, detail := readRemoteProcToken(pid)
				if !ok {
					return remoteProcToken{}, fmt.Errorf("namespace PID %d at host PID %d is not live: %s", nsPID, pid, detail)
				}
				return token, nil
			}
		}
	}
	return remoteProcToken{}, fmt.Errorf("no host process matches namespace %s PID %d", ns, nsPID)
}

func remoteHelperTokens(t *testing.T, root string, rec remoteReadyRecord, cleanup *remoteTokenCleanup) map[string]remoteProcToken {
	t.Helper()
	nsRaw, err := os.ReadFile(filepath.Join(root, "ns"))
	if err != nil {
		t.Fatalf("reading helper namespace: %v", err)
	}
	ns := strings.TrimSpace(string(nsRaw))
	order := []struct {
		name string
		pid  int
	}{
		{"parent", rec.parent},
		{"term", rec.term},
		{"child", rec.child},
		{"grandchild", rec.grandchild},
	}
	tokens := map[string]remoteProcToken{}
	var failures []string
	for _, entry := range order {
		token, err := lookupRemoteNamespaceToken(ns, entry.pid)
		if err != nil {
			failures = append(failures, err.Error())
			continue
		}
		cleanup.add(entry.name, token)
		tokens[entry.name] = token
	}
	if len(failures) > 0 {
		t.Fatalf("mapping helper descendants: %s", strings.Join(failures, "; "))
	}
	if tokens["parent"].pid == tokens["child"].pid || tokens["child"].pid == tokens["grandchild"].pid || tokens["parent"].pid == tokens["grandchild"].pid {
		t.Fatalf("helper PIDs are not distinct: %+v", tokens)
	}
	if tokens["child"].ppid != tokens["parent"].pid {
		t.Fatalf("child ppid = %d, want parent %d", tokens["child"].ppid, tokens["parent"].pid)
	}
	if tokens["grandchild"].ppid != tokens["child"].pid {
		t.Fatalf("grandchild ppid = %d, want child %d", tokens["grandchild"].ppid, tokens["child"].pid)
	}
	if tokens["grandchild"].sid == tokens["parent"].sid || tokens["grandchild"].pgrp == tokens["parent"].pgrp {
		t.Fatalf("grandchild did not leave the parent session/group: parent=%+v grandchild=%+v", tokens["parent"], tokens["grandchild"])
	}
	return tokens
}

func requireRemoteTermIgnored(t *testing.T, tok remoteProcToken) {
	t.Helper()
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", tok.pid))
	if err != nil {
		t.Fatalf("reading process %d status: %v", tok.pid, err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "SigIgn:") {
			value := strings.TrimSpace(strings.TrimPrefix(line, "SigIgn:"))
			mask, err := strconv.ParseUint(value, 16, 64)
			if err != nil {
				t.Fatalf("parsing SigIgn %q: %v", line, err)
			}
			if mask&(uint64(1)<<(15-1)) == 0 {
				t.Fatalf("ordinary child %d does not ignore SIGTERM: %q", tok.pid, line)
			}
			return
		}
	}
	t.Fatalf("process %d status has no SigIgn line", tok.pid)
}

func releaseRemoteFIFO(t *testing.T, dir, name string) {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		file, err := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY, 0)
		if err != nil {
			done <- err
			return
		}
		_, writeErr := file.WriteString("release\n")
		closeErr := file.Close()
		if writeErr != nil {
			done <- writeErr
			return
		}
		done <- closeErr
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("releasing helper: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("releasing helper blocked for 5s")
	}
}

func awaitRemoteCleverToken(t *testing.T, root string, cleanup *remoteTokenCleanup) remoteProcToken {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		pidRaw, pidErr := os.ReadFile(filepath.Join(root, "clever.pid"))
		nsRaw, nsErr := os.ReadFile(filepath.Join(root, "clever.ns"))
		if pidErr == nil && nsErr == nil {
			pid, err := strconv.Atoi(strings.TrimSpace(string(pidRaw)))
			if err == nil && pid > 0 {
				token, err := lookupRemoteNamespaceToken(strings.TrimSpace(string(nsRaw)), pid)
				if err == nil {
					cleanup.add("clever", token)
					return token
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("clever launch did not report its descendant within 15s (pid %v, ns %v)", pidErr, nsErr)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func waitRemoteCondition(t *testing.T, what string, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", d, what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func awaitRemoteSignal[T any](t *testing.T, ch <-chan T, what string, d time.Duration) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(d):
		var zero T
		t.Fatalf("timed out after %s waiting for %s", d, what)
		return zero
	}
}

type stubEnforcedExecutor struct {
	name string
}

func (s stubEnforcedExecutor) Name() string {
	if s.name == "" {
		return "stub-enforced"
	}
	return s.name
}

func (stubEnforcedExecutor) Capabilities() exec.Capabilities {
	return exec.Capabilities{Detach: false, ProcessTree: exec.ProcessTreeEnforced}
}

func (stubEnforcedExecutor) Start(context.Context, exec.Command, io.Writer) (exec.Process, error) {
	return nil, errors.New("stub executor does not start commands")
}

func startStubHost(t *testing.T, root string, tools map[string]core.Tool, edit func(*host.Config)) *host.Host {
	t.Helper()
	if tools == nil {
		tools = map[string]core.Tool{}
	}
	if _, ok := tools["bash"]; !ok {
		tools["bash"] = bash.New(bash.WithExecutor(stubEnforcedExecutor{}))
	}
	listen := startupListen(runtime.GOOS, filepath.Join(shortSocketDir(t), "ws.sock"))
	cfg := host.Config{
		Listen:        listen,
		Root:          root,
		CredentialEnv: integrationCredEnv,
		LookupEnv:     lookupEnv(map[string]string{integrationCredEnv: integrationCredential}),
		Tools:         tools,
	}
	if edit != nil {
		edit(&cfg)
	}
	h, err := host.New(cfg)
	if err != nil {
		if errors.Is(err, host.ErrContainmentUnavailable) {
			skipOrFailContainment(t, err)
		}
		t.Fatalf("host.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("host Serve: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("host Serve did not stop")
		}
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		_ = h.Close(closeCtx)
	})
	return h
}

func dialRemoteWorkspace(t *testing.T, h *host.Host, d *remote.Dialer) core.WorkspaceClient {
	t.Helper()
	client, err := d.Dial(context.Background(), core.WorkspaceTarget{
		Name:          "ws",
		Address:       h.Addr(),
		CredentialEnv: integrationCredEnv,
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func dialRemoteWorkspaceWithTransport(t *testing.T, h *host.Host, rt http.RoundTripper) core.WorkspaceClient {
	t.Helper()
	d := integrationDialer(integrationCredEnv, integrationCredential)
	remote.SetTestTransport(d, rt)
	return dialRemoteWorkspace(t, h, d)
}

func hostBaseTransport(t *testing.T, h *host.Host) *http.Transport {
	t.Helper()
	ct := newCaptureTransport(t, h.Addr())
	t.Cleanup(ct.close)
	return ct.base
}

func hostRawBase(t *testing.T, h *host.Host) string {
	t.Helper()
	parsed, err := protocol.ParseAddress(h.Addr())
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Scheme == "unix" {
		return "http://workspace"
	}
	return "http://" + parsed.Target
}

func workspaceRequest(client core.WorkspaceClient, tool string, args json.RawMessage) core.WorkspaceRequest {
	return core.WorkspaceRequest{
		Workspace: "ws",
		Root:      client.Info().Root,
		Tool:      tool,
		Arguments: args,
	}
}

type remoteGatePrepared struct{ name string }

func (p remoteGatePrepared) Summary() string { return p.name }

type remotePrepareGate struct {
	name        string
	entered     chan struct{}
	release     chan struct{}
	enteredOnce sync.Once
	releaseOnce sync.Once
	prepares    atomic.Int32
	calls       atomic.Int32
}

func newRemotePrepareGate(name string) *remotePrepareGate {
	return &remotePrepareGate{name: name, entered: make(chan struct{}), release: make(chan struct{})}
}

func (g *remotePrepareGate) Spec() core.ToolSpec { return core.ToolSpec{Name: g.name} }

func (g *remotePrepareGate) Prepare(json.RawMessage, core.PrepareEnv) (core.Prepared, error) {
	g.prepares.Add(1)
	g.enteredOnce.Do(func() { close(g.entered) })
	<-g.release
	return remoteGatePrepared{name: g.name}, nil
}

func (g *remotePrepareGate) Call(context.Context, core.Prepared, core.ToolEnv) (core.ToolResult, error) {
	g.calls.Add(1)
	return core.ToolResult{Text: "called"}, nil
}

func (g *remotePrepareGate) releaseNow() { g.releaseOnce.Do(func() { close(g.release) }) }

type remoteBlockingCallTool struct {
	name        string
	entered     chan struct{}
	release     chan struct{}
	releaseOnce sync.Once
	calls       atomic.Int32
	canceled    atomic.Int32
}

func newRemoteBlockingCallTool(name string, enterCap int, withRelease bool) *remoteBlockingCallTool {
	tool := &remoteBlockingCallTool{name: name, entered: make(chan struct{}, enterCap)}
	if withRelease {
		tool.release = make(chan struct{})
	}
	return tool
}

func (b *remoteBlockingCallTool) Spec() core.ToolSpec { return core.ToolSpec{Name: b.name} }
func (b *remoteBlockingCallTool) Prepare(json.RawMessage, core.PrepareEnv) (core.Prepared, error) {
	return remoteGatePrepared{name: b.name}, nil
}
func (b *remoteBlockingCallTool) Call(ctx context.Context, _ core.Prepared, _ core.ToolEnv) (core.ToolResult, error) {
	b.calls.Add(1)
	select {
	case b.entered <- struct{}{}:
	default:
	}
	if b.release != nil {
		select {
		case <-b.release:
			return core.ToolResult{Text: "healthy-ok"}, nil
		case <-ctx.Done():
			b.canceled.Add(1)
			return core.ToolResult{Text: "partial-before-cancel", IsError: true}, nil
		}
	}
	<-ctx.Done()
	b.canceled.Add(1)
	return core.ToolResult{Text: "partial-before-cancel", IsError: true}, nil
}
func (b *remoteBlockingCallTool) releaseNow() {
	if b.release != nil {
		b.releaseOnce.Do(func() { close(b.release) })
	}
}

type remoteHoldTool struct {
	name         string
	started      chan struct{}
	canceled     chan struct{}
	release      chan struct{}
	startedOnce  sync.Once
	canceledOnce sync.Once
	releaseOnce  sync.Once
	calls        atomic.Int32
}

func newRemoteHoldTool(name string) *remoteHoldTool {
	return &remoteHoldTool{name: name, started: make(chan struct{}), canceled: make(chan struct{}), release: make(chan struct{})}
}

func (h *remoteHoldTool) Spec() core.ToolSpec { return core.ToolSpec{Name: h.name} }
func (h *remoteHoldTool) Prepare(json.RawMessage, core.PrepareEnv) (core.Prepared, error) {
	return remoteGatePrepared{name: h.name}, nil
}
func (h *remoteHoldTool) Call(ctx context.Context, _ core.Prepared, _ core.ToolEnv) (core.ToolResult, error) {
	h.calls.Add(1)
	h.startedOnce.Do(func() { close(h.started) })
	<-ctx.Done()
	h.canceledOnce.Do(func() { close(h.canceled) })
	<-h.release
	return core.ToolResult{Text: "stopped partial", IsError: true}, nil
}
func (h *remoteHoldTool) releaseNow() { h.releaseOnce.Do(func() { close(h.release) }) }

type gatedEnforcedExecutor struct {
	stubEnforcedExecutor
	entered        chan struct{}
	cancelObserved chan struct{}
	release        chan struct{}
	enteredOnce    sync.Once
	cancelOnce     sync.Once
	releaseOnce    sync.Once
	started        atomic.Bool
}

func newGatedEnforcedExecutor() *gatedEnforcedExecutor {
	return &gatedEnforcedExecutor{
		entered:        make(chan struct{}),
		cancelObserved: make(chan struct{}),
		release:        make(chan struct{}),
	}
}

func (g *gatedEnforcedExecutor) Start(ctx context.Context, _ exec.Command, _ io.Writer) (exec.Process, error) {
	g.enteredOnce.Do(func() { close(g.entered) })
	canceled := false
	select {
	case <-g.release:
	case <-ctx.Done():
		canceled = true
		g.cancelOnce.Do(func() { close(g.cancelObserved) })
		<-g.release
	}
	if ctx.Err() != nil || canceled {
		g.cancelOnce.Do(func() { close(g.cancelObserved) })
		return nil, ctx.Err()
	}
	g.started.Store(true)
	return remoteInstantProcess{}, nil
}

func (g *gatedEnforcedExecutor) releaseNow() { g.releaseOnce.Do(func() { close(g.release) }) }

type remoteInstantProcess struct{}

func (remoteInstantProcess) Wait() (int, error) { return 0, nil }
func (remoteInstantProcess) Kill()              {}
func (remoteInstantProcess) Stopped() bool      { return false }

type remoteCancelObserver struct {
	base http.RoundTripper
	ch   chan int
}

func newRemoteCancelObserver(base http.RoundTripper) *remoteCancelObserver {
	return &remoteCancelObserver{base: base, ch: make(chan int, 8)}
}

func (o *remoteCancelObserver) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := o.base.RoundTrip(r)
	if r.URL.Path == protocol.RouteCancel {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		select {
		case o.ch <- status:
		default:
		}
	}
	return resp, err
}

func awaitCancelStatus(t *testing.T, ch <-chan int, want int) {
	t.Helper()
	select {
	case status := <-ch:
		if status != want {
			t.Fatalf("/v1/cancel status = %d, want %d", status, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("no /v1/cancel response observed within 5s (want %d)", want)
	}
}

type remoteRawReply struct {
	status  int
	result  protocol.Result
	message string
	data    []byte
}

func (r remoteRawReply) ok(t *testing.T) protocol.Result {
	t.Helper()
	if r.status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body %s", r.status, r.data)
	}
	if r.result.IsError {
		t.Fatalf("result is an error: %s", r.result.Text)
	}
	return r.result
}

type remoteRawHost struct {
	t      *testing.T
	client *http.Client
	base   string
	auth   string
	root   string
}

func newRemoteRawHost(t *testing.T, h *host.Host) *remoteRawHost {
	t.Helper()
	ct := newCaptureTransport(t, h.Addr())
	t.Cleanup(ct.close)
	rh := &remoteRawHost{
		t:      t,
		client: &http.Client{Transport: ct, Timeout: 10 * time.Second},
		base:   hostRawBase(t, h),
		auth:   protocol.AuthorizationHeader(integrationCredential),
	}
	body, err := protocol.Encode(protocol.InfoRequest{Version: protocol.Version}, protocol.MaxRequestBytes)
	if err != nil {
		t.Fatal(err)
	}
	status, data := rh.do(http.MethodGet, protocol.RouteInfo, body)
	if status != http.StatusOK {
		t.Fatalf("handshake status = %d, body %s", status, data)
	}
	var info protocol.InfoResponse
	if err := protocol.Decode(bytes.NewReader(data), protocol.MaxResponseBytes, &info); err != nil {
		t.Fatalf("decoding handshake: %v", err)
	}
	rh.root = info.Root
	return rh
}

func (r *remoteRawHost) do(method, route string, body []byte) (int, []byte) {
	r.t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, r.base+route, reader)
	if err != nil {
		r.t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set(protocol.HeaderAuthorization, r.auth)
	req.Header.Set("Content-Type", protocol.ContentTypeJSON)
	req.Header.Set("Accept", protocol.ContentTypeJSON)
	resp, err := r.client.Do(req)
	if err != nil {
		r.t.Fatalf("%s %s: %v", method, route, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		r.t.Fatalf("reading %s %s response: %v", method, route, err)
	}
	return resp.StatusCode, data
}

func (r *remoteRawHost) callBody(callID, tool string, args map[string]any) []byte {
	r.t.Helper()
	rawArgs, err := json.Marshal(args)
	if err != nil {
		r.t.Fatal(err)
	}
	body, err := protocol.Encode(protocol.CallRequest{
		Version:      protocol.Version,
		CallID:       callID,
		Workspace:    "ws",
		Tool:         tool,
		Arguments:    rawArgs,
		ExpectedRoot: r.root,
	}, protocol.MaxRequestBytes)
	if err != nil {
		r.t.Fatal(err)
	}
	return body
}

func parseRemoteRawReply(t *testing.T, status int, data []byte) remoteRawReply {
	t.Helper()
	reply := remoteRawReply{status: status, data: data}
	if status >= 200 && status < 300 {
		var answer protocol.CallResponse
		if err := protocol.Decode(bytes.NewReader(data), protocol.MaxResponseBytes, &answer); err != nil {
			t.Fatalf("decoding call response %q: %v", data, err)
		}
		reply.result = answer.Result
		return reply
	}
	var payload protocol.ErrorResponse
	if err := protocol.Decode(bytes.NewReader(data), protocol.MaxResponseBytes, &payload); err != nil {
		t.Fatalf("decoding error response %q: %v", data, err)
	}
	reply.message = payload.Message
	return reply
}

func (r *remoteRawHost) call(callID, tool string, args map[string]any) remoteRawReply {
	r.t.Helper()
	body := r.callBody(callID, tool, args)
	status, data := r.do(http.MethodPost, protocol.RouteCall, body)
	return parseRemoteRawReply(r.t, status, data)
}

func (r *remoteRawHost) startCall(callID, tool string, args map[string]any) <-chan remoteRawReply {
	r.t.Helper()
	out := make(chan remoteRawReply, 1)
	go func() {
		body := r.callBody(callID, tool, args)
		req, err := http.NewRequest(http.MethodPost, r.base+protocol.RouteCall, bytes.NewReader(body))
		if err != nil {
			out <- remoteRawReply{data: []byte(err.Error())}
			return
		}
		req.Header.Set(protocol.HeaderAuthorization, r.auth)
		req.Header.Set("Content-Type", protocol.ContentTypeJSON)
		req.Header.Set("Accept", protocol.ContentTypeJSON)
		resp, err := r.client.Do(req)
		if err != nil {
			out <- remoteRawReply{data: []byte(err.Error())}
			return
		}
		defer resp.Body.Close()
		data, readErr := io.ReadAll(resp.Body)
		if readErr != nil {
			out <- remoteRawReply{data: []byte(readErr.Error())}
			return
		}
		out <- remoteRawReply{status: resp.StatusCode, data: data}
	}()
	return out
}

func (r *remoteRawHost) cancel(callID string) (int, string) {
	r.t.Helper()
	body, err := protocol.Encode(protocol.CancelRequest{CallID: callID}, protocol.MaxRequestBytes)
	if err != nil {
		r.t.Fatal(err)
	}
	status, data := r.do(http.MethodPost, protocol.RouteCancel, body)
	if status == http.StatusOK {
		return status, ""
	}
	var payload protocol.ErrorResponse
	if err := protocol.Decode(bytes.NewReader(data), protocol.MaxResponseBytes, &payload); err != nil {
		r.t.Fatalf("decoding cancel error %q: %v", data, err)
	}
	return status, payload.Message
}

func remoteWorkspaceOptions(addr string) *core.WorkspaceOptions {
	return &core.WorkspaceOptions{Remotes: map[string]core.RemoteWorkspace{
		"api": {Address: addr, CredentialEnv: integrationCredEnv},
	}}
}

func remoteSessionOptions(t *testing.T, tr core.ChatTransport, sink core.RecordSink, ws *core.WorkspaceOptions, tweak func(*core.Options)) core.Options {
	t.Helper()
	opts := integrationOptions(t, tr, sink, t.TempDir(), ws, remote.NewDialer().Dial)
	opts.WorkspaceDialer = integrationDialer(integrationCredEnv, integrationCredential).Dial
	if tweak != nil {
		tweak(&opts)
	}
	return opts
}

func TestCancelRemoteBashStopsProcessTree(t *testing.T) {
	hostRoot := t.TempDir()
	writeRemoteHelper(t, hostRoot)
	h := startIntegrationHost(t, "", hostRoot, integrationCredEnv, integrationCredential, nil)
	tr := integrationTransport(integrationTurns(
		integrationCall("c1", "bash", map[string]any{"workspace": "api", "command": "sh ./helper.sh parent ."}),
	)...)
	sink := pootest.NewSink()
	opts := remoteSessionOptions(t, tr, sink, remoteWorkspaceOptions(h.Addr()), nil)
	s := startIntegrationSession(t, opts)
	cleanup := registerRemoteTokenCleanup(t)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if _, err := s.Prompt(ctx, "cancel foreground"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	rec := awaitRemoteReadyRecord(t, hostRoot)
	tokens := remoteHelperTokens(t, hostRoot, rec, cleanup)
	requireRemoteTermIgnored(t, tokens["term"])

	if _, err := s.Send("stop that", core.Interrupt); err != nil {
		t.Fatalf("Send interrupt: %v", err)
	}
	res, err := s.Wait(ctx)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if res.Reason == core.ReasonCancelled {
		t.Fatalf("an interrupt ended the run: %q", res.Reason)
	}
	results := integrationResults(sink, "bash")
	if len(results) != 1 {
		t.Fatalf("bash results = %d, want 1", len(results))
	}
	result := results[0]
	if result.Outcome != core.OutcomeCancelled || !result.IsError {
		t.Fatalf("interrupted call outcome = %q IsError=%v text=%q, want cancelled error", result.Outcome, result.IsError, result.Text)
	}
	if !strings.Contains(result.Text, "partial output before ready") {
		t.Fatalf("interrupted call text = %q, want the partial output", result.Text)
	}
	if !strings.Contains(result.Text, core.CancelledInterruptedText) {
		t.Fatalf("interrupted call text = %q, want the interrupt note", result.Text)
	}
	waitRemoteTokensGone(t, tokens)
}

func TestCancelRemoteBackgroundJobStopsProcessTree(t *testing.T) {
	hostRoot := t.TempDir()
	writeRemoteHelper(t, hostRoot)
	h := startIntegrationHost(t, "", hostRoot, integrationCredEnv, integrationCredential, nil)
	tr := integrationTransport(integrationTurns(
		integrationCall("bg", "bash", map[string]any{
			"workspace": "api", "command": "sh ./helper.sh parent .", "background": true,
		}),
	)...)
	sink := pootest.NewSink()
	opts := remoteSessionOptions(t, tr, sink, remoteWorkspaceOptions(h.Addr()), func(o *core.Options) {
		o.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
	})
	s := startIntegrationSession(t, opts)
	cleanup := registerRemoteTokenCleanup(t)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if _, err := s.Prompt(ctx, "cancel background job"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	rec := awaitRemoteReadyRecord(t, hostRoot)
	tokens := remoteHelperTokens(t, hostRoot, rec, cleanup)
	requireRemoteTermIgnored(t, tokens["term"])

	var running bool
	for _, job := range s.Jobs() {
		if job.JobID == "j1" && job.Status == core.JobRunning {
			running = true
		}
	}
	if !running {
		t.Fatalf("session jobs = %+v, want j1 running", s.Jobs())
	}
	if !strings.Contains(strings.Join(s.JobsRunning(), ","), "j1") {
		t.Fatalf("running jobs = %v, want j1", s.JobsRunning())
	}

	if err := s.CancelJob("j1"); err != nil {
		t.Fatalf("CancelJob: %v", err)
	}
	res, err := s.Wait(ctx)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if res.Reason == core.ReasonCancelled {
		t.Fatalf("cancelling a job ended the run: %q", res.Reason)
	}
	waitCtx, waitCancel := context.WithTimeout(ctx, 10*time.Second)
	defer waitCancel()
	if err := sink.WaitRecords(waitCtx, "job.ended", 1); err != nil {
		t.Fatalf("waiting for job.ended: %v", err)
	}
	var ended *core.JobEndedRecord
	for _, record := range sink.Records() {
		if end, ok := record.(*core.JobEndedRecord); ok {
			ended = end
		}
	}
	if ended == nil || ended.Outcome != core.OutcomeCancelled {
		t.Fatalf("job.ended = %+v, want cancelled", ended)
	}
	if !strings.Contains(ended.Text, "partial output before ready") {
		t.Fatalf("cancelled job text = %q, want the partial output", ended.Text)
	}
	waitRemoteTokensGone(t, tokens)
}

func TestRemoteBackgroundJobRunsAndDeliversResult(t *testing.T) {
	const gate = "remote-job-gate"
	call := integrationCall("c1", "bash", map[string]any{
		"command":    `while [ ! -f ` + gate + ` ]; do sleep 0.01; done; printf remote-bg-ok`,
		"background": true,
	})
	call.Arguments = addWorkspace(t, call.Arguments, "ws")
	scenario := []pootest.Call{call}
	p := prepareParity(t, nil, scenario, func(opts *core.Options) {
		opts.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	releaseGate := func() {
		for _, root := range []string{p.localRoot, p.hostRoot} {
			_ = os.WriteFile(filepath.Join(root, gate), []byte("go"), 0o600)
		}
	}
	t.Cleanup(releaseGate)
	if _, err := p.local.Prompt(ctx, "parity"); err != nil {
		t.Fatalf("local Prompt: %v", err)
	}
	if _, err := p.remote.Prompt(ctx, "parity"); err != nil {
		t.Fatalf("remote Prompt: %v", err)
	}
	if err := p.localSink.WaitRecords(ctx, "job.started", 1); err != nil {
		t.Fatalf("local job.started: %v", err)
	}
	if err := p.remoteSink.WaitRecords(ctx, "job.started", 1); err != nil {
		t.Fatalf("remote job.started: %v", err)
	}
	localRunning := p.local.JobsRunning()
	remoteRunning := p.remote.JobsRunning()
	if len(localRunning) != 1 || len(remoteRunning) != 1 || localRunning[0] != remoteRunning[0] {
		t.Fatalf("running jobs local=%v remote=%v, want the same running job", localRunning, remoteRunning)
	}
	localJobs := p.local.Jobs()
	remoteJobs := p.remote.Jobs()
	if len(localJobs) != len(remoteJobs) {
		t.Fatalf("jobs local=%+v remote=%+v, want matching transitions", localJobs, remoteJobs)
	}
	for i := range localJobs {
		if localJobs[i].Status != remoteJobs[i].Status || localJobs[i].Tool != remoteJobs[i].Tool {
			t.Fatalf("job status local=%+v remote=%+v, want matching transitions", localJobs[i], remoteJobs[i])
		}
	}
	releaseGate()
	localRes, err := p.local.Wait(ctx)
	if err != nil || localRes.Reason != core.ReasonEndTurn {
		t.Fatalf("local settle: %+v, %v", localRes, err)
	}
	remoteRes, err := p.remote.Wait(ctx)
	if err != nil || remoteRes.Reason != core.ReasonEndTurn {
		t.Fatalf("remote settle: %+v, %v", remoteRes, err)
	}
	for name, sink := range map[string]*pootest.Sink{"local": p.localSink, "remote": p.remoteSink} {
		if err := sink.WaitRecords(ctx, "job.ended", 1); err != nil {
			t.Fatalf("%s job.ended: %v", name, err)
		}
		if err := sink.WaitRecords(ctx, "input.delivered", 1); err != nil {
			t.Fatalf("%s input.delivered: %v", name, err)
		}
		var delivered *core.InputDeliveredRecord
		for _, rec := range sink.Records() {
			if d, ok := rec.(*core.InputDeliveredRecord); ok {
				delivered = d
			}
		}
		if delivered == nil || delivered.Mode != core.InputModeJob {
			t.Fatalf("%s delivered input = %+v, want a job input", name, delivered)
		}
	}
	localEnd := jobEnded(t, p.localSink)
	remoteEnd := jobEnded(t, p.remoteSink)
	if localEnd.Outcome != remoteEnd.Outcome || localEnd.TimedOut != remoteEnd.TimedOut ||
		p.normalize(localEnd.Text) != p.normalize(remoteEnd.Text) {
		t.Fatalf("job end differs:\n local=%+v\n remote=%+v", localEnd, remoteEnd)
	}
	if remoteEnd.Outcome != core.OutcomeOK || !strings.Contains(remoteEnd.Text, "remote-bg-ok") {
		t.Fatalf("remote job end = %+v, want OK with output", remoteEnd)
	}
	if len(p.local.JobsRunning()) != 0 || len(p.remote.JobsRunning()) != 0 {
		t.Fatalf("terminal jobs still running: local=%v remote=%v", p.local.JobsRunning(), p.remote.JobsRunning())
	}
}

func TestRemoteJobTimeoutStopsProcessTree(t *testing.T) {
	hostRoot := t.TempDir()
	writeRemoteHelper(t, hostRoot)
	h := startIntegrationHost(t, "", hostRoot, integrationCredEnv, integrationCredential, nil)
	tr := integrationTransport(integrationTurns(
		integrationCall("bg", "bash", map[string]any{
			"workspace": "api", "command": "sh ./helper.sh parent .", "background": true,
		}),
	)...)
	sink := pootest.NewSink()
	opts := remoteSessionOptions(t, tr, sink, remoteWorkspaceOptions(h.Addr()), func(o *core.Options) {
		o.Jobs = core.JobOptions{OnIdle: core.OnIdleHold, Timeout: time.Hour}
	})
	s := startIntegrationSession(t, opts)
	timeoutTrigger := make(chan context.CancelCauseFunc, 4)
	restoreHooks := s.SetJobRaceHooks(&core.JobRaceHooks{
		JobTimeoutTrigger: func(_ time.Duration, cancel context.CancelCauseFunc) (stop func()) {
			timeoutTrigger <- cancel
			return func() {}
		},
	})
	t.Cleanup(restoreHooks)
	cleanup := registerRemoteTokenCleanup(t)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if _, err := s.Prompt(ctx, "remote job timeout"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	jobCancel := awaitRemoteSignal(t, timeoutTrigger, "the injected job timeout trigger", 10*time.Second)
	rec := awaitRemoteReadyRecord(t, hostRoot)
	tokens := remoteHelperTokens(t, hostRoot, rec, cleanup)

	jobCancel(context.DeadlineExceeded)
	res, err := s.Wait(ctx)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if res.Reason == core.ReasonCancelled {
		t.Fatalf("a job timeout ended the run: %q", res.Reason)
	}
	waitCtx, waitCancel := context.WithTimeout(ctx, 10*time.Second)
	defer waitCancel()
	if err := sink.WaitRecords(waitCtx, "job.ended", 1); err != nil {
		t.Fatalf("waiting for job.ended: %v", err)
	}
	var ended *core.JobEndedRecord
	for _, record := range sink.Records() {
		if end, ok := record.(*core.JobEndedRecord); ok {
			ended = end
		}
	}
	if ended == nil || !ended.TimedOut || ended.Outcome != core.OutcomeError {
		t.Fatalf("job.ended = %+v, want timed out error", ended)
	}
	if !strings.Contains(ended.Text, "partial output before ready") {
		t.Fatalf("timed-out job text = %q, want preserved partial output", ended.Text)
	}
	waitRemoteTokensGone(t, tokens)
}

func TestRemoteWorkspaceRefusesDetachWithoutCapability(t *testing.T) {
	t.Run("recognized shorthand refused by the authoritative host", func(t *testing.T) {
		hostRoot := t.TempDir()
		h := startIntegrationHost(t, "", hostRoot, integrationCredEnv, integrationCredential, nil)
		tr := integrationTransport(integrationTurns(
			integrationCall("setsid", "bash", map[string]any{"workspace": "api", "command": "setsid sleep 30 &"}),
		)...)
		sink := pootest.NewSink()
		opts := remoteSessionOptions(t, tr, sink, remoteWorkspaceOptions(h.Addr()), nil)
		s := startIntegrationSession(t, opts)
		runIntegrationSession(t, s, "setsid shorthand")
		results := integrationResults(sink, "bash")
		if len(results) != 1 || !results[0].IsError {
			t.Fatalf("bash result = %+v, want a refusal", results)
		}
		_, after, ok := strings.Cut(results[0].Text, "\n")
		if !ok || after != remoteDetachUnsupportedMessage {
			t.Fatalf("setsid refusal = %q, want exact %q", results[0].Text, remoteDetachUnsupportedMessage)
		}
	})

	t.Run("explicit jobs detach on a remote service", func(t *testing.T) {
		hostRoot := t.TempDir()
		writeRemoteHelper(t, hostRoot)
		h := startIntegrationHost(t, "", hostRoot, integrationCredEnv, integrationCredential, nil)
		tr := integrationTransport(
			pootest.Turn{Calls: []pootest.Call{integrationCall("start", "bash", map[string]any{"workspace": "api", "command": "nohup sh ./helper.sh parent . &"})}},
			pootest.Turn{Text: "done"},
			pootest.Turn{Calls: []pootest.Call{integrationCall("detach", "jobs", map[string]any{"action": "detach", "job": "j1"})}},
			pootest.Turn{Text: "done"},
		)
		sink := pootest.NewSink()
		opts := remoteSessionOptions(t, tr, sink, remoteWorkspaceOptions(h.Addr()), func(o *core.Options) {
			o.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
		})
		s := startIntegrationSession(t, opts)
		cleanup := registerRemoteTokenCleanup(t)

		runIntegrationSession(t, s, "start remote service")
		rec := awaitRemoteReadyRecord(t, hostRoot)
		tokens := remoteHelperTokens(t, hostRoot, rec, cleanup)
		runIntegrationSession(t, s, "detach remote service")

		var startText, detachText string
		for _, record := range sink.Records() {
			r, ok := record.(*core.ToolResultRecord)
			if !ok {
				continue
			}
			switch r.CallID {
			case "start":
				startText = r.Text
			case "detach":
				detachText = r.Text
			}
		}
		if !strings.Contains(startText, "Started service j1") || strings.Contains(startText, "detach") {
			t.Fatalf("remote service receipt = %q, want no detach advice", startText)
		}
		_, after, ok := strings.Cut(detachText, "\n")
		if !ok || after != remoteDetachUnsupportedMessage {
			t.Fatalf("jobs detach result = %q, want exact %q", detachText, remoteDetachUnsupportedMessage)
		}
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		waitRemoteTokensGone(t, tokens)
	})

	t.Run("cleverer spelling runs and dies at teardown", func(t *testing.T) {
		hostRoot := t.TempDir()
		writeRemoteCleverHelper(t, hostRoot)
		h := startIntegrationHost(t, "", hostRoot, integrationCredEnv, integrationCredential, nil)
		tr := integrationTransport(integrationTurns(
			integrationCall("clever", "bash", map[string]any{"workspace": "api", "command": "sh ./clever.sh"}),
		)...)
		sink := pootest.NewSink()
		opts := remoteSessionOptions(t, tr, sink, remoteWorkspaceOptions(h.Addr()), nil)
		s := startIntegrationSession(t, opts)
		cleanup := registerRemoteTokenCleanup(t)

		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		if _, err := s.Prompt(ctx, "clever launch"); err != nil {
			t.Fatalf("Prompt: %v", err)
		}
		token := awaitRemoteCleverToken(t, hostRoot, cleanup)
		releaseRemoteFIFO(t, hostRoot, "release.fifo")
		res, err := s.Wait(ctx)
		if err != nil || res.Reason != core.ReasonEndTurn {
			t.Fatalf("settle: %+v, %v", res, err)
		}
		results := integrationResults(sink, "bash")
		if len(results) != 1 {
			t.Fatalf("bash results = %d, want 1", len(results))
		}
		if strings.Contains(results[0].Text, remoteDetachUnsupportedMessage) {
			t.Fatalf("cleverer launch was refused: %q", results[0].Text)
		}
		waitRemoteTokensGone(t, map[string]remoteProcToken{"clever": token})
	})
}

func TestCancelRemoteJobOnSessionClose(t *testing.T) {
	hostRoot := t.TempDir()
	writeRemoteHelper(t, hostRoot)
	h := startIntegrationHost(t, "", hostRoot, integrationCredEnv, integrationCredential, nil)
	tr := integrationTransport(integrationTurns(
		integrationCall("bg", "bash", map[string]any{
			"workspace": "api", "command": "sh ./helper.sh parent .", "background": true,
		}),
	)...)
	sink := pootest.NewSink()
	opts := remoteSessionOptions(t, tr, sink, remoteWorkspaceOptions(h.Addr()), func(o *core.Options) {
		o.Jobs = core.JobOptions{OnIdle: core.OnIdleHold}
	})
	s := startIntegrationSession(t, opts)
	cleanup := registerRemoteTokenCleanup(t)

	if _, err := s.Prompt(context.Background(), "remote job close"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	rec := awaitRemoteReadyRecord(t, hostRoot)
	tokens := remoteHelperTokens(t, hostRoot, rec, cleanup)
	if !strings.Contains(strings.Join(s.JobsRunning(), ","), "j1") {
		t.Fatalf("running jobs = %v, want j1", s.JobsRunning())
	}
	closed := make(chan error, 1)
	go func() { closed <- s.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("session close blocked for 15s")
	}
	waitRemoteTokensGone(t, tokens)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sink.WaitRecords(ctx, "job.ended", 1); err != nil {
		t.Fatalf("job.ended after close: %v", err)
	}
	var ended *core.JobEndedRecord
	for _, record := range sink.Records() {
		if end, ok := record.(*core.JobEndedRecord); ok {
			ended = end
		}
	}
	if ended == nil || ended.Cause != core.CauseSessionClosed || ended.Outcome != core.OutcomeCancelled {
		t.Fatalf("job.ended after close = %+v, want session closed cancellation", ended)
	}
}

func TestRemoteServiceRetainsNoJobTimeout(t *testing.T) {
	hostRoot := t.TempDir()
	writeRemoteHelper(t, hostRoot)
	h := startIntegrationHost(t, "", hostRoot, integrationCredEnv, integrationCredential, nil)
	tr := integrationTransport(integrationTurns(
		integrationCall("svc", "bash", map[string]any{"workspace": "api", "command": "nohup sh ./helper.sh parent . &"}),
	)...)
	sink := pootest.NewSink()
	opts := remoteSessionOptions(t, tr, sink, remoteWorkspaceOptions(h.Addr()), func(o *core.Options) {
		o.Jobs = core.JobOptions{OnIdle: core.OnIdleHold, Timeout: time.Nanosecond}
	})
	s := startIntegrationSession(t, opts)
	var timeoutTriggers atomic.Int32
	restoreHooks := s.SetJobRaceHooks(&core.JobRaceHooks{
		JobTimeoutTrigger: func(time.Duration, context.CancelCauseFunc) func() {
			timeoutTriggers.Add(1)
			return func() {}
		},
	})
	t.Cleanup(restoreHooks)
	cleanup := registerRemoteTokenCleanup(t)

	runIntegrationSession(t, s, "remote service timeout")
	rec := awaitRemoteReadyRecord(t, hostRoot)
	tokens := remoteHelperTokens(t, hostRoot, rec, cleanup)
	if got := timeoutTriggers.Load(); got != 0 {
		t.Fatalf("remote service armed a job timeout %d times, want none", got)
	}
	if !strings.Contains(strings.Join(s.JobsRunning(), ","), "j1") {
		t.Fatalf("running jobs = %v, want the live remote service", s.JobsRunning())
	}
	if err := s.CancelJob("j1"); err != nil {
		t.Fatalf("CancelJob: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := sink.WaitRecords(ctx, "job.ended", 1); err != nil {
		t.Fatalf("job.ended: %v", err)
	}
	waitRemoteTokensGone(t, tokens)
	if got := timeoutTriggers.Load(); got != 0 {
		t.Fatalf("remote service armed a job timeout after cancellation: %d", got)
	}
}

// --- protocol and race tests using a stub containment host ---

func TestRemoteWorkspaceCancelBeforeRegistration(t *testing.T) {
	root := t.TempDir()
	h := startStubHost(t, root, nil, nil)
	base := hostBaseTransport(t, h)

	callSeen := make(chan struct{})
	cancelStatuses := make(chan int, 4)
	var seenOnce sync.Once
	var mu sync.Mutex
	callAborted := false
	cancelCount := 0
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case protocol.RouteCall:
			seenOnce.Do(func() { close(callSeen) })
			<-r.Context().Done()
			mu.Lock()
			callAborted = true
			mu.Unlock()
			return nil, r.Context().Err()
		case protocol.RouteCancel:
			resp, err := base.RoundTrip(r)
			status := 0
			if resp != nil {
				status = resp.StatusCode
			}
			mu.Lock()
			cancelCount++
			mu.Unlock()
			select {
			case cancelStatuses <- status:
			default:
			}
			return resp, err
		default:
			return base.RoundTrip(r)
		}
	})
	client := dialRemoteWorkspaceWithTransport(t, h, transport)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := client.Call(ctx, workspaceRequest(client, "read", json.RawMessage(`{"path":"a"}`)))
		done <- err
	}()
	awaitRemoteSignal(t, callSeen, "the blocked call request", 5*time.Second)
	cancel()
	status := awaitRemoteSignal(t, cancelStatuses, "the unacknowledged cancel response", 5*time.Second)
	if status != http.StatusNotFound {
		t.Fatalf("cancel before registration status = %d, want 404", status)
	}
	err := awaitRemoteSignal(t, done, "the cancelled call", 5*time.Second)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "ws") {
		t.Fatalf("cancelled call error = %v, want workspace-named context.Canceled", err)
	}
	mu.Lock()
	aborted := callAborted
	cancels := cancelCount
	mu.Unlock()
	if !aborted {
		t.Fatal("the unacknowledged cancellation did not abort the pending call request")
	}
	if cancels != 1 {
		t.Fatalf("cancel requests = %d, want exactly one", cancels)
	}
}

func TestRemoteWorkspaceCancelWhilePreparing(t *testing.T) {
	root := t.TempDir()
	gate := newRemotePrepareGate("gate")
	h := startStubHost(t, root, map[string]core.Tool{"gate": gate}, nil)
	t.Cleanup(gate.releaseNow)
	observer := newRemoteCancelObserver(hostBaseTransport(t, h))
	client := dialRemoteWorkspaceWithTransport(t, h, observer)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan callOutcome, 1)
	go func() {
		res, err := client.Call(ctx, workspaceRequest(client, "gate", json.RawMessage(`{}`)))
		done <- callOutcome{res: res, err: err}
	}()
	awaitRemoteSignal(t, gate.entered, "the preparing gate tool", 5*time.Second)
	cancel()
	awaitCancelStatus(t, observer.ch, http.StatusOK)
	gate.releaseNow()
	out := awaitRemoteSignal(t, done, "the cancelled preparing call", 10*time.Second)
	if !errors.Is(out.err, context.Canceled) {
		t.Fatalf("cancelled preparing call error = %v, want context.Canceled", out.err)
	}
	if !out.res.IsError {
		t.Fatalf("cancelled preparing result = %+v, want an error result", out.res)
	}
	if gate.calls.Load() != 0 {
		t.Fatalf("the tool ran %d times after cancellation while preparing", gate.calls.Load())
	}
}

type callOutcome struct {
	res core.ToolResult
	err error
}

func callRemoteBounded(t *testing.T, client core.WorkspaceClient, what string, req core.WorkspaceRequest) callOutcome {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out := make(chan callOutcome, 1)
	go func() {
		res, err := client.Call(ctx, req)
		out <- callOutcome{res: res, err: err}
	}()
	return awaitRemoteSignal(t, out, what, 8*time.Second)
}

func TestRemoteWorkspaceCancelWhileStarting(t *testing.T) {
	root := t.TempDir()
	executor := newGatedEnforcedExecutor()
	tools := map[string]core.Tool{"bash": bash.New(bash.WithExecutor(executor))}
	h := startStubHost(t, root, tools, nil)
	t.Cleanup(executor.releaseNow)
	observer := newRemoteCancelObserver(hostBaseTransport(t, h))
	client := dialRemoteWorkspaceWithTransport(t, h, observer)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan callOutcome, 1)
	go func() {
		res, err := client.Call(ctx, workspaceRequest(client, "bash", json.RawMessage(`{"command":"printf should-not-run > side.txt"}`)))
		done <- callOutcome{res: res, err: err}
	}()
	awaitRemoteSignal(t, executor.entered, "the starting executor", 5*time.Second)
	cancel()
	awaitCancelStatus(t, observer.ch, http.StatusOK)
	awaitRemoteSignal(t, executor.cancelObserved, "the host call cancellation at the starting executor", 10*time.Second)
	executor.releaseNow()
	out := awaitRemoteSignal(t, done, "the cancelled starting call", 10*time.Second)
	if !errors.Is(out.err, context.Canceled) {
		t.Fatalf("cancelled starting call error = %v, want context.Canceled", out.err)
	}
	if !out.res.IsError {
		t.Fatalf("cancelled starting result = %+v, want an error result", out.res)
	}
	if executor.started.Load() {
		t.Fatal("the executor started the command after cancellation")
	}
	if _, err := os.Stat(filepath.Join(root, "side.txt")); !os.IsNotExist(err) {
		t.Fatalf("the cancelled starting command wrote a file: %v", err)
	}
}

func TestRemoteWorkspaceCancelDuringFlush(t *testing.T) {
	t.Run("partial response is returned", func(t *testing.T) {
		flushStarted := make(chan struct{})
		cancelSeen := make(chan string, 1)
		releaseRest := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseRest) }) }
		addr := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case protocol.RouteInfo:
				w.Header().Set("Content-Type", protocol.ContentTypeJSON)
				_, _ = w.Write(infoJSON("/root"))
			case protocol.RouteCall:
				body, err := io.ReadAll(r.Body)
				if err != nil {
					return
				}
				var call protocol.CallRequest
				if err := protocol.Decode(bytes.NewReader(body), protocol.MaxRequestBytes, &call); err != nil {
					return
				}
				full, err := protocol.Encode(protocol.CallResponse{Result: protocol.Result{Text: "flush-partial-output"}}, protocol.MaxResponseBytes)
				if err != nil {
					return
				}
				w.Header().Set("Content-Type", protocol.ContentTypeJSON)
				w.Header().Set("Content-Length", strconv.Itoa(len(full)))
				w.WriteHeader(http.StatusOK)
				half := len(full) / 2
				_, _ = w.Write(full[:half])
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
				close(flushStarted)
				<-releaseRest
				_, _ = w.Write(full[half:])
			case protocol.RouteCancel:
				body, err := io.ReadAll(r.Body)
				if err != nil {
					return
				}
				var req protocol.CancelRequest
				if err := protocol.Decode(bytes.NewReader(body), protocol.MaxRequestBytes, &req); err != nil {
					return
				}
				select {
				case cancelSeen <- req.CallID:
				default:
				}
				w.Header().Set("Content-Type", protocol.ContentTypeJSON)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{}`))
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
			}
		})
		t.Cleanup(release)
		client, err := integrationDialer(integrationCredEnv, integrationCredential).Dial(context.Background(), core.WorkspaceTarget{
			Name: "flushbox", Address: addr, CredentialEnv: integrationCredEnv,
		})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer client.Close()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan callOutcome, 1)
		go func() {
			res, err := client.Call(ctx, core.WorkspaceRequest{Workspace: "flushbox", Root: "/root", Tool: "read", Arguments: json.RawMessage(`{"path":"a"}`)})
			done <- callOutcome{res: res, err: err}
		}()
		awaitRemoteSignal(t, flushStarted, "the partially flushed response", 5*time.Second)
		cancel()
		id := awaitRemoteSignal(t, cancelSeen, "the cancel request during flush", 5*time.Second)
		if id == "" {
			t.Fatal("cancel request during flush carried no call id")
		}
		release()
		out := awaitRemoteSignal(t, done, "the call cancelled during flush", 10*time.Second)
		if !errors.Is(out.err, context.Canceled) {
			t.Fatalf("flush-cancel error = %v, want context.Canceled", out.err)
		}
		if out.res.Text != "flush-partial-output" {
			t.Fatalf("flush-cancel result = %+v, want the partial response preserved", out.res)
		}
	})

	t.Run("grace exhaustion aborts the transport", func(t *testing.T) {
		flushStarted := make(chan struct{})
		cancelHandled := make(chan struct{})
		aborted := make(chan struct{})
		addr := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case protocol.RouteInfo:
				w.Header().Set("Content-Type", protocol.ContentTypeJSON)
				_, _ = w.Write(infoJSON("/root"))
			case protocol.RouteCall:
				_, _ = io.Copy(io.Discard, r.Body)
				full := []byte(`{"result":{"text":"never-completes"}}`)
				w.Header().Set("Content-Type", protocol.ContentTypeJSON)
				w.Header().Set("Content-Length", strconv.Itoa(len(full)))
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(full[:10])
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
				close(flushStarted)
				<-r.Context().Done()
				close(aborted)
			case protocol.RouteCancel:
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", protocol.ContentTypeJSON)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{}`))
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
				select {
				case <-cancelHandled:
				default:
					close(cancelHandled)
				}
			}
		})
		d := integrationDialer(integrationCredEnv, integrationCredential)
		remote.SetCancelTimingForTest(d, 150*time.Millisecond, 2*time.Second)
		client, err := d.Dial(context.Background(), core.WorkspaceTarget{
			Name: "gracebox", Address: addr, CredentialEnv: integrationCredEnv,
		})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer client.Close()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan callOutcome, 1)
		go func() {
			res, err := client.Call(ctx, core.WorkspaceRequest{Workspace: "gracebox", Root: "/root", Tool: "read", Arguments: json.RawMessage(`{"path":"a"}`)})
			done <- callOutcome{res: res, err: err}
		}()
		awaitRemoteSignal(t, flushStarted, "the stalled response", 5*time.Second)
		cancel()
		awaitRemoteSignal(t, cancelHandled, "the cancel acknowledgment", 5*time.Second)
		start := time.Now()
		out := awaitRemoteSignal(t, done, "the grace-exhausted call", 5*time.Second)
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("grace exhaustion took %v, want bounded by the shortened grace", elapsed)
		}
		if !errors.Is(out.err, context.Canceled) {
			t.Fatalf("grace-exhausted error = %v, want context.Canceled", out.err)
		}
		awaitRemoteSignal(t, aborted, "the server seeing the aborted original request", 5*time.Second)
	})
}

func TestRemoteWorkspaceCancelUnknownAndRepeated(t *testing.T) {
	root := t.TempDir()
	hold := newRemoteHoldTool("hold")
	t.Cleanup(hold.releaseNow)
	h := startStubHost(t, root, map[string]core.Tool{"hold": hold}, nil)
	rh := newRemoteRawHost(t, h)

	if status, message := rh.cancel("never-started"); status != http.StatusNotFound || message != "workspace host: call not found" {
		t.Fatalf("unknown cancel = %d %q, want 404 call not found", status, message)
	}
	replies := rh.startCall("hold-1", "hold", map[string]any{})
	awaitRemoteSignal(t, hold.started, "the held call", 5*time.Second)
	if status, message := rh.cancel("hold-1"); status != http.StatusOK {
		t.Fatalf("first active cancel = %d %q, want 200", status, message)
	}
	awaitRemoteSignal(t, hold.canceled, "the held call cancellation", 5*time.Second)
	if status, message := rh.cancel("hold-1"); status != http.StatusOK {
		t.Fatalf("repeated active cancel = %d %q, want 200 while active", status, message)
	}
	hold.releaseNow()
	raw := awaitRemoteSignal(t, replies, "the cancelled held call reply", 5*time.Second)
	reply := parseRemoteRawReply(t, raw.status, raw.data)
	if reply.status != http.StatusOK || !reply.result.IsError || !strings.Contains(reply.result.Text, "stopped partial") {
		t.Fatalf("held call reply = %+v, want the partial error result", reply)
	}
	waitRemoteCondition(t, "the completed call to unregister", 5*time.Second, func() bool {
		status, _ := rh.cancel("hold-1")
		return status == http.StatusNotFound
	})
	if status, _ := rh.cancel("hold-1"); status != http.StatusNotFound {
		t.Fatalf("cancel after completion = %d, want 404", status)
	}
	if got := hold.calls.Load(); got != 1 {
		t.Fatalf("hold tool calls = %d, want 1", got)
	}
}

func TestRemoteWorkspaceDuplicateCallIDsRejected(t *testing.T) {
	t.Run("empty call id is rejected", func(t *testing.T) {
		root := t.TempDir()
		h := startStubHost(t, root, nil, nil)
		rh := newRemoteRawHost(t, h)
		reply := rh.call("", "read", map[string]any{})
		if reply.status != http.StatusBadRequest || reply.message != "workspace host: call id is required" {
			t.Fatalf("empty call id = %d %q, want 400 call id required", reply.status, reply.message)
		}
	})

	t.Run("duplicate active call id is rejected", func(t *testing.T) {
		root := t.TempDir()
		blocker := newRemoteBlockingCallTool("blocker", 2, true)
		t.Cleanup(blocker.releaseNow)
		h := startStubHost(t, root, map[string]core.Tool{"blocker": blocker}, nil)
		rh := newRemoteRawHost(t, h)
		replies := rh.startCall("same-id", "blocker", map[string]any{})
		awaitRemoteSignal(t, blocker.entered, "the first active call", 5*time.Second)
		duplicate := rh.call("same-id", "blocker", map[string]any{})
		if duplicate.status != http.StatusConflict {
			t.Fatalf("duplicate active call status = %d, want 409; body %s", duplicate.status, duplicate.data)
		}
		if duplicate.message != "workspace host: call id is already active" {
			t.Fatalf("duplicate call message = %q", duplicate.message)
		}
		if got := blocker.calls.Load(); got != 1 {
			t.Fatalf("tool started %d times, want the duplicate to start nothing", got)
		}
		blocker.releaseNow()
		raw := awaitRemoteSignal(t, replies, "the first call reply", 5*time.Second)
		parseRemoteRawReply(t, raw.status, raw.data).ok(t)
	})

	t.Run("client call ids are unique opaque and independent of handles", func(t *testing.T) {
		root := t.TempDir()
		blocker := newRemoteBlockingCallTool("blocker", 4, true)
		t.Cleanup(blocker.releaseNow)
		h := startStubHost(t, root, map[string]core.Tool{"blocker": blocker}, nil)
		d, capture := integrationDialerWithTransport(t, h.Addr(), integrationCredEnv, integrationCredential)
		client, err := d(context.Background(), core.WorkspaceTarget{Name: "ws", Address: h.Addr(), CredentialEnv: integrationCredEnv})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer client.Close()
		req := workspaceRequest(client, "blocker", json.RawMessage(`{}`))
		req.SessionID, req.RunID, req.Handle, req.JobID = "session-1", "run-1", "handle-1", "job-1"
		errCh := make(chan error, 2)
		for range 2 {
			go func() {
				_, err := client.Call(context.Background(), req)
				errCh <- err
			}()
		}
		awaitRemoteSignal(t, blocker.entered, "the first concurrent call", 5*time.Second)
		awaitRemoteSignal(t, blocker.entered, "the second concurrent call", 5*time.Second)
		blocker.releaseNow()
		for range 2 {
			if err := awaitRemoteSignal(t, errCh, "a concurrent call", 5*time.Second); err != nil {
				t.Fatalf("concurrent call error: %v", err)
			}
		}
		requests := capture.callRequests()
		if len(requests) != 2 {
			t.Fatalf("call requests = %d, want 2", len(requests))
		}
		seen := map[string]bool{}
		for _, sent := range requests {
			if sent.CallID == "" {
				t.Fatal("empty call id sent")
			}
			if seen[sent.CallID] {
				t.Fatalf("duplicate call id sent: %q", sent.CallID)
			}
			seen[sent.CallID] = true
			for _, handle := range []string{"session-1", "run-1", "handle-1", "job-1"} {
				if sent.CallID == handle {
					t.Fatalf("call id %q is not independent of session handles", sent.CallID)
				}
			}
		}
	})
}

func TestRemoteWorkspaceShutdownDuringStartup(t *testing.T) {
	root := t.TempDir()
	executor := newGatedEnforcedExecutor()
	h := startStubHost(t, root, map[string]core.Tool{"bash": bash.New(bash.WithExecutor(executor))}, nil)
	t.Cleanup(executor.releaseNow)
	client := dialRemoteWorkspace(t, h, integrationDialer(integrationCredEnv, integrationCredential))

	done := make(chan callOutcome, 1)
	go func() {
		res, err := client.Call(context.Background(), workspaceRequest(client, "bash", json.RawMessage(`{"command":"printf should-not-run > side.txt"}`)))
		done <- callOutcome{res: res, err: err}
	}()
	awaitRemoteSignal(t, executor.entered, "the starting executor during shutdown", 5*time.Second)
	closed := make(chan error, 1)
	go func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer closeCancel()
		closed <- h.Close(closeCtx)
	}()
	awaitRemoteSignal(t, executor.cancelObserved, "host shutdown cancelling the starting call", 10*time.Second)
	executor.releaseNow()
	out := awaitRemoteSignal(t, done, "the call interrupted by host shutdown", 10*time.Second)
	if !out.res.IsError && out.err == nil {
		t.Fatalf("shutdown call returned success: %+v", out)
	}
	if executor.started.Load() {
		t.Fatal("the executor started the command during host shutdown")
	}
	if _, err := os.Stat(filepath.Join(root, "side.txt")); !os.IsNotExist(err) {
		t.Fatalf("the shutdown-interrupted command wrote a file: %v", err)
	}
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not finish after the starting call returned")
	}
}

func TestRemoteWorkspaceConcurrentClose(t *testing.T) {
	root := t.TempDir()
	tool := newRemoteBlockingCallTool("blocker", 8, false)
	h := startStubHost(t, root, map[string]core.Tool{"blocker": tool}, nil)
	client := dialRemoteWorkspace(t, h, integrationDialer(integrationCredEnv, integrationCredential))

	const callers = 4
	callCtx, callCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer callCancel()
	outcomes := make(chan callOutcome, callers)
	for range callers {
		go func() {
			res, err := client.Call(callCtx, workspaceRequest(client, "blocker", json.RawMessage(`{}`)))
			outcomes <- callOutcome{res: res, err: err}
		}()
	}
	for i := range callers {
		awaitRemoteSignal(t, tool.entered, fmt.Sprintf("blocked call %d", i+1), 10*time.Second)
	}

	closers := make(chan error, 4)
	for range 4 {
		go func() { closers <- client.Close() }()
	}
	for i := range 4 {
		select {
		case err := <-closers:
			if err != nil {
				t.Fatalf("concurrent Close %d: %v", i+1, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("concurrent Close %d blocked", i+1)
		}
	}
	for i := range callers {
		out := awaitRemoteSignal(t, outcomes, fmt.Sprintf("aborted call %d", i+1), 5*time.Second)
		if out.err == nil {
			t.Fatalf("call %d succeeded after Close: %+v", i+1, out.res)
		}
	}
	afterClose := callRemoteBounded(t, client, "the call after Close", workspaceRequest(client, "blocker", json.RawMessage(`{}`)))
	if afterClose.err == nil || !errors.Is(afterClose.err, remote.ErrClientClosed) {
		t.Fatalf("call after Close error = %v, want ErrClientClosed", afterClose.err)
	}
	waitRemoteCondition(t, "all aborted tool calls to observe cancellation", 5*time.Second, func() bool {
		return tool.canceled.Load() == callers
	})
}

func TestRemoteWorkspaceHealthyLongCallUsesCallerTimeout(t *testing.T) {
	t.Run("caller deadline cause cancels and preserves partial output", func(t *testing.T) {
		root := t.TempDir()
		tool := newRemoteBlockingCallTool("blocker", 4, false)
		h := startStubHost(t, root, map[string]core.Tool{"blocker": tool}, nil)
		client := dialRemoteWorkspace(t, h, integrationDialer(integrationCredEnv, integrationCredential))
		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		done := make(chan callOutcome, 1)
		go func() {
			res, err := client.Call(ctx, workspaceRequest(client, "blocker", json.RawMessage(`{}`)))
			done <- callOutcome{res: res, err: err}
		}()
		awaitRemoteSignal(t, tool.entered, "the blocking tool entry", 5*time.Second)
		start := time.Now()
		cancel(context.DeadlineExceeded)
		out := awaitRemoteSignal(t, done, "the timed-out call", 5*time.Second)
		elapsed := time.Since(start)
		if !errors.Is(out.err, context.DeadlineExceeded) {
			t.Fatalf("timeout call error = %v, want DeadlineExceeded", out.err)
		}
		if !strings.Contains(out.res.Text, "partial-before-cancel") {
			t.Fatalf("timeout call result = %+v, want preserved partial output", out.res)
		}
		if elapsed > 10*time.Second {
			t.Fatalf("timeout call took %v, want bounded", elapsed)
		}
		waitRemoteCondition(t, "the host tool to observe cancellation", 5*time.Second, func() bool {
			return tool.canceled.Load() == 1
		})
	})

	t.Run("healthy call survives a short injected cancel budget without timing startup", func(t *testing.T) {
		root := t.TempDir()
		tool := newRemoteBlockingCallTool("blocker", 4, true)
		t.Cleanup(tool.releaseNow)
		h := startStubHost(t, root, map[string]core.Tool{"blocker": tool}, nil)
		d := integrationDialer(integrationCredEnv, integrationCredential)
		const budget = 25 * time.Millisecond
		remote.SetCancelTimingForTest(d, budget, budget)
		client := dialRemoteWorkspace(t, h, d)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan callOutcome, 1)
		go func() {
			res, err := client.Call(ctx, workspaceRequest(client, "blocker", json.RawMessage(`{}`)))
			done <- callOutcome{res: res, err: err}
		}()
		awaitRemoteSignal(t, tool.entered, "the healthy call entry", 5*time.Second)
		select {
		case out := <-done:
			t.Fatalf("healthy call ended during the short cancel budget: %+v, %v", out.res, out.err)
		case <-time.After(4 * budget):
		}
		tool.releaseNow()
		out := awaitRemoteSignal(t, done, "the healthy call result", 5*time.Second)
		if out.err != nil {
			t.Fatalf("healthy call error: %v", out.err)
		}
		if out.res.Text != "healthy-ok" {
			t.Fatalf("healthy call result = %+v, want healthy-ok", out.res)
		}
	})
}
