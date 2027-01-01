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
	osexec "os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/safety/exec"
	"github.com/sdougbrown/poo/safety/exec/bwrap"
	"github.com/sdougbrown/poo/tool/bash"
	"github.com/sdougbrown/poo/workspace/host"
	"github.com/sdougbrown/poo/workspace/protocol"
	"github.com/sdougbrown/poo/workspace/remote"
)

type remoteGatedMasker struct {
	dir         string
	entered     chan struct{}
	release     chan struct{}
	enteredOnce sync.Once
	releaseOnce sync.Once
}

func newRemoteGatedMasker(dir string) *remoteGatedMasker {
	return &remoteGatedMasker{dir: dir, entered: make(chan struct{}), release: make(chan struct{})}
}

func (m *remoteGatedMasker) Expand(root string) ([]string, error) {
	if root == m.dir {
		m.enteredOnce.Do(func() { close(m.entered) })
		<-m.release
	}
	return nil, nil
}

func (m *remoteGatedMasker) releaseNow() { m.releaseOnce.Do(func() { close(m.release) }) }

type remoteObservingExecutor struct {
	inner        *bwrap.Executor
	canceled     chan struct{}
	canceledOnce sync.Once
}

func newRemoteObservingExecutor(inner *bwrap.Executor) *remoteObservingExecutor {
	return &remoteObservingExecutor{inner: inner, canceled: make(chan struct{})}
}

func (o *remoteObservingExecutor) Name() string { return o.inner.Name() }
func (o *remoteObservingExecutor) Capabilities() exec.Capabilities {
	return o.inner.Capabilities()
}
func (o *remoteObservingExecutor) Start(ctx context.Context, c exec.Command, out io.Writer) (exec.Process, error) {
	context.AfterFunc(ctx, func() { o.canceledOnce.Do(func() { close(o.canceled) }) })
	return o.inner.Start(ctx, c, out)
}

func remoteShellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

func writeRemoteCountingBwrap(t *testing.T, real, log string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "bwrap")
	script := "#!/bin/sh\n" +
		"printf 'launch\\n' >> " + remoteShellQuote(log) + "\n" +
		"exec " + remoteShellQuote(real) + " \"$@\"\n"
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatalf("writing the counting launcher: %v", err)
	}
	return path
}

func countRemoteLaunches(t *testing.T, log string) int {
	t.Helper()
	data, err := os.ReadFile(log)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatalf("reading the launcher log: %v", err)
	}
	return strings.Count(string(data), "launch\n")
}

func remoteRequiredBwrap(t *testing.T) string {
	t.Helper()
	real, err := osexec.LookPath("bwrap")
	if err != nil {
		if os.Getenv(requireContainmentEnv) != "" {
			t.Fatalf("containment is required but bwrap is unavailable: %v", err)
		}
		t.Skipf("bwrap is unavailable: %v", err)
	}
	return real
}

func startRemoteBwrapHost(t *testing.T, root string, executor exec.Executor) *host.Host {
	t.Helper()
	tools := map[string]core.Tool{"bash": bash.New(bash.WithExecutor(executor))}
	return startIntegrationHost(t, "", root, integrationCredEnv, integrationCredential, func(cfg *host.Config) {
		cfg.Tools = tools
	})
}

func TestRemoteWorkspaceCancelDuringMaskExpansion(t *testing.T) {
	real := remoteRequiredBwrap(t)
	launches := filepath.Join(t.TempDir(), "launches.log")
	launcher := writeRemoteCountingBwrap(t, real, launches)
	root := t.TempDir()
	masker := newRemoteGatedMasker(root)
	t.Cleanup(masker.releaseNow)
	executor, err := bwrap.New(bwrap.Options{Binary: launcher, Masker: masker})
	if err != nil {
		skipOrFailContainment(t, err)
	}
	before := countRemoteLaunches(t, launches)
	h := startRemoteBwrapHost(t, root, executor)
	observer := newRemoteCancelObserver(hostBaseTransport(t, h))
	client := dialRemoteWorkspaceWithTransport(t, h, observer)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan callOutcome, 1)
	go func() {
		res, err := client.Call(ctx, workspaceRequest(client, "bash", json.RawMessage(`{"command":"printf hello > marker"}`)))
		done <- callOutcome{res: res, err: err}
	}()
	awaitRemoteSignal(t, masker.entered, "the gated bwrap mask expansion", 15*time.Second)
	cancel()
	awaitCancelStatus(t, observer.ch, http.StatusOK)
	masker.releaseNow()

	out := awaitRemoteSignal(t, done, "the cancelled mask-expansion call", 15*time.Second)
	if !errors.Is(out.err, context.Canceled) {
		t.Fatalf("cancelled mask-expansion call error = %v, want context.Canceled", out.err)
	}
	if after := countRemoteLaunches(t, launches); after != before {
		t.Fatalf("bwrap launcher invocations = %d, want %d after cancellation", after, before)
	}
	if _, err := os.Stat(filepath.Join(root, "marker")); !os.IsNotExist(err) {
		t.Fatalf("the cancelled masked command wrote marker: %v", err)
	}
}

func TestRemoteWorkspaceShutdownDuringMaskExpansion(t *testing.T) {
	real := remoteRequiredBwrap(t)
	launches := filepath.Join(t.TempDir(), "launches.log")
	launcher := writeRemoteCountingBwrap(t, real, launches)
	root := t.TempDir()
	masker := newRemoteGatedMasker(root)
	t.Cleanup(masker.releaseNow)
	inner, err := bwrap.New(bwrap.Options{Binary: launcher, Masker: masker})
	if err != nil {
		skipOrFailContainment(t, err)
	}
	executor := newRemoteObservingExecutor(inner)
	before := countRemoteLaunches(t, launches)
	h := startRemoteBwrapHost(t, root, executor)
	client := dialRemoteWorkspace(t, h, integrationDialer(integrationCredEnv, integrationCredential))

	done := make(chan callOutcome, 1)
	go func() {
		res, err := client.Call(context.Background(), workspaceRequest(client, "bash", json.RawMessage(`{"command":"printf hello > marker"}`)))
		done <- callOutcome{res: res, err: err}
	}()
	awaitRemoteSignal(t, masker.entered, "the gated bwrap mask expansion before shutdown", 15*time.Second)
	closed := make(chan error, 1)
	go func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer closeCancel()
		closed <- h.Close(closeCtx)
	}()
	awaitRemoteSignal(t, executor.canceled, "host shutdown cancelling the masked call", 15*time.Second)
	masker.releaseNow()

	out := awaitRemoteSignal(t, done, "the shutdown-interrupted mask-expansion call", 15*time.Second)
	if out.err == nil && !out.res.IsError {
		t.Fatalf("shutdown mask-expansion call returned success: %+v", out)
	}
	if after := countRemoteLaunches(t, launches); after != before {
		t.Fatalf("bwrap launcher invocations = %d, want %d after shutdown cancellation", after, before)
	}
	if _, err := os.Stat(filepath.Join(root, "marker")); !os.IsNotExist(err) {
		t.Fatalf("the shutdown-cancelled masked command wrote marker: %v", err)
	}
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not finish after the masked call returned")
	}
}

type remoteDelayedBody struct {
	inner    io.ReadCloser
	ctx      context.Context
	release  <-chan struct{}
	onRead   func()
	readOnce sync.Once
}

func (b *remoteDelayedBody) Read(p []byte) (int, error) {
	b.readOnce.Do(func() {
		if b.onRead != nil {
			b.onRead()
		}
	})
	if b.ctx != nil {
		select {
		case <-b.release:
			if err := b.ctx.Err(); err != nil {
				return 0, err
			}
		case <-b.ctx.Done():
			return 0, b.ctx.Err()
		}
	} else {
		<-b.release
	}
	return b.inner.Read(p)
}

func (b *remoteDelayedBody) Close() error { return b.inner.Close() }

type remoteHeldPendingTransport struct {
	base           http.RoundTripper
	callSeen       chan struct{}
	callRelease    chan struct{}
	cancelStatus   chan int
	cancelRelease  chan struct{}
	callHeldOnce   sync.Once
	releaseOnce    sync.Once
	readCancelBody atomic.Bool
	forwardedHeld  atomic.Bool
	abortedHeld    atomic.Bool
}

func newRemoteHeldPendingTransport(base http.RoundTripper) *remoteHeldPendingTransport {
	return &remoteHeldPendingTransport{
		base:          base,
		callSeen:      make(chan struct{}),
		callRelease:   make(chan struct{}),
		cancelStatus:  make(chan int, 4),
		cancelRelease: make(chan struct{}),
	}
}

func (h *remoteHeldPendingTransport) releaseNow() {
	h.releaseOnce.Do(func() {
		close(h.callRelease)
		close(h.cancelRelease)
	})
}

func (h *remoteHeldPendingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	switch r.URL.Path {
	case protocol.RouteCall:
		first := false
		h.callHeldOnce.Do(func() { first = true })
		if first {
			close(h.callSeen)
			select {
			case <-r.Context().Done():
				h.abortedHeld.Store(true)
				return nil, r.Context().Err()
			case <-h.callRelease:
				if err := r.Context().Err(); err != nil {
					h.abortedHeld.Store(true)
					return nil, err
				}
				h.forwardedHeld.Store(true)
			}
		}
		return h.base.RoundTrip(r)
	case protocol.RouteCancel:
		resp, err := h.base.RoundTrip(r)
		if err == nil && resp != nil {
			select {
			case h.cancelStatus <- resp.StatusCode:
			default:
			}
			if resp.StatusCode == http.StatusNotFound {
				resp.Body = &remoteDelayedBody{
					inner:   resp.Body,
					ctx:     r.Context(),
					release: h.cancelRelease,
					onRead:  func() { h.readCancelBody.Store(true) },
				}
			}
		}
		return resp, err
	default:
		return h.base.RoundTrip(r)
	}
}

func TestRemoteWorkspaceCancelPendingRequestAfter404(t *testing.T) {
	root := t.TempDir()
	tool := newRemoteBlockingCallTool("blocker", 4, true)
	t.Cleanup(tool.releaseNow)
	h := startStubHost(t, root, map[string]core.Tool{"blocker": tool}, nil)
	transport := newRemoteHeldPendingTransport(hostBaseTransport(t, h))
	t.Cleanup(transport.releaseNow)
	client := dialRemoteWorkspaceWithTransport(t, h, transport)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan callOutcome, 1)
	go func() {
		res, err := client.Call(ctx, workspaceRequest(client, "blocker", json.RawMessage(`{}`)))
		done <- callOutcome{res: res, err: err}
	}()
	awaitRemoteSignal(t, transport.callSeen, "the releasable pending request", 5*time.Second)
	cancel()
	if status := awaitRemoteSignal(t, transport.cancelStatus, "the pending cancel response", 5*time.Second); status != http.StatusNotFound {
		t.Fatalf("pending cancel status = %d, want 404", status)
	}
	out := awaitRemoteSignal(t, done, "the aborted pending call", 3*time.Second)
	if !errors.Is(out.err, context.Canceled) {
		t.Fatalf("aborted pending call error = %v, want context.Canceled", out.err)
	}
	if transport.readCancelBody.Load() {
		t.Fatal("the client read the delayed 404 body before aborting the pending call")
	}
	if transport.forwardedHeld.Load() || !transport.abortedHeld.Load() {
		t.Fatalf("pending request forwarded=%v aborted=%v, want aborted before forwarding", transport.forwardedHeld.Load(), transport.abortedHeld.Load())
	}
	if calls := tool.calls.Load(); calls != 0 {
		t.Fatalf("the pending call ran %d times after the 404 cancel", calls)
	}

	transport.releaseNow()
	tool.releaseNow()
	control := callRemoteBounded(t, client, "the healthy control call after the aborted pending call", workspaceRequest(client, "blocker", json.RawMessage(`{}`)))
	if control.err != nil {
		t.Fatalf("healthy control call after the aborted pending call: %v", control.err)
	}
	if calls := tool.calls.Load(); calls != 1 {
		t.Fatalf("healthy control call count = %d, want 1", calls)
	}
}

type remoteHeldResponseTransport struct {
	base         http.RoundTripper
	callID       chan string
	bodyRead     chan struct{}
	bodyRelease  chan struct{}
	cancelStatus chan int
	callAborted  chan struct{}
	holdOnce     sync.Once
	bodyOnce     sync.Once
	abortOnce    sync.Once
	releaseOnce  sync.Once
}

func newRemoteHeldResponseTransport(base http.RoundTripper) *remoteHeldResponseTransport {
	return &remoteHeldResponseTransport{
		base:         base,
		callID:       make(chan string, 4),
		bodyRead:     make(chan struct{}),
		bodyRelease:  make(chan struct{}),
		cancelStatus: make(chan int, 4),
		callAborted:  make(chan struct{}),
	}
}

func (h *remoteHeldResponseTransport) releaseBodyNow() {
	h.releaseOnce.Do(func() { close(h.bodyRelease) })
}

func (h *remoteHeldResponseTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	switch r.URL.Path {
	case protocol.RouteCall:
		r.Body = newRecordingRequestBody(r.Body, r.ContentLength, func(body []byte) {
			var call protocol.CallRequest
			if protocol.Decode(bytes.NewReader(body), protocol.MaxRequestBytes, &call) == nil {
				select {
				case h.callID <- call.CallID:
				default:
				}
			}
		})
		resp, err := h.base.RoundTrip(r)
		if err != nil || resp == nil || resp.StatusCode != http.StatusOK {
			return resp, err
		}
		first := false
		h.holdOnce.Do(func() { first = true })
		if first {
			resp.Body = &remoteDelayedBody{
				inner:   resp.Body,
				ctx:     r.Context(),
				release: h.bodyRelease,
				onRead:  func() { h.bodyOnce.Do(func() { close(h.bodyRead) }) },
			}
			context.AfterFunc(r.Context(), func() { h.abortOnce.Do(func() { close(h.callAborted) }) })
		}
		return resp, err
	case protocol.RouteCancel:
		resp, err := h.base.RoundTrip(r)
		if err == nil && resp != nil {
			select {
			case h.cancelStatus <- resp.StatusCode:
			default:
			}
		}
		return resp, err
	default:
		return h.base.RoundTrip(r)
	}
}

func TestRemoteWorkspaceCancelCompletedResponseAfter404(t *testing.T) {
	root := t.TempDir()
	tool := newRemoteBlockingCallTool("blocker", 4, true)
	t.Cleanup(tool.releaseNow)
	h := startStubHost(t, root, map[string]core.Tool{"blocker": tool}, nil)
	transport := newRemoteHeldResponseTransport(hostBaseTransport(t, h))
	t.Cleanup(transport.releaseBodyNow)
	client := dialRemoteWorkspaceWithTransport(t, h, transport)
	raw := newRemoteRawHost(t, h)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan callOutcome, 1)
	go func() {
		res, err := client.Call(ctx, workspaceRequest(client, "blocker", json.RawMessage(`{}`)))
		done <- callOutcome{res: res, err: err}
	}()
	awaitRemoteSignal(t, tool.entered, "the completing tool", 5*time.Second)
	callID := awaitRemoteSignal(t, transport.callID, "the call id", 5*time.Second)
	tool.releaseNow()
	awaitRemoteSignal(t, transport.bodyRead, "the held successful response body", 5*time.Second)
	waitRemoteCondition(t, "the host call registration to release", 5*time.Second, func() bool {
		status, _ := raw.cancel(callID)
		return status == http.StatusNotFound
	})
	cancel()
	status := awaitRemoteSignal(t, transport.cancelStatus, "the post-unregister cancel response", 5*time.Second)
	if status != http.StatusNotFound {
		t.Fatalf("post-unregister cancel status = %d, want 404", status)
	}
	select {
	case <-transport.callAborted:
	case <-time.After(200 * time.Millisecond):
	}
	transport.releaseBodyNow()
	out := awaitRemoteSignal(t, done, "the call with a post-unregister 404", 5*time.Second)
	if !errors.Is(out.err, context.Canceled) {
		t.Fatalf("post-unregister cancel error = %v, want context.Canceled", out.err)
	}
	if out.res.Text != "healthy-ok" {
		t.Fatalf("post-unregister cancel result = %+v, want the successful response preserved", out.res)
	}
}

func TestRemoteWorkspaceDirectClientCancellationCause(t *testing.T) {
	root := t.TempDir()
	tool := newRemoteBlockingCallTool("blocker", 4, true)
	t.Cleanup(tool.releaseNow)
	h := startStubHost(t, root, map[string]core.Tool{"blocker": tool}, nil)
	client := dialRemoteWorkspace(t, h, integrationDialer(integrationCredEnv, integrationCredential))

	t.Run("deadline cause before send", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(context.DeadlineExceeded)
		_, err := client.Call(ctx, workspaceRequest(client, "blocker", json.RawMessage(`{}`)))
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("pre-send deadline cause error = %v, want DeadlineExceeded", err)
		}
		if strings.Contains(err.Error(), "context canceled") {
			t.Fatalf("pre-send deadline cause error text = %q, want deadline text", err.Error())
		}
	})

	t.Run("wrapped deadline cause keeps identity without detail", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(fmt.Errorf("caller detail sentinel: %w", context.DeadlineExceeded))
		_, err := client.Call(ctx, workspaceRequest(client, "blocker", json.RawMessage(`{}`)))
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("wrapped deadline cause error = %v, want DeadlineExceeded", err)
		}
		if strings.Contains(err.Error(), "caller detail sentinel") {
			t.Fatalf("wrapped deadline cause disclosed the raw cause: %v", err)
		}
	})

	t.Run("ordinary cancellation keeps canceled classification", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(errors.New("private caller detail"))
		_, err := client.Call(ctx, workspaceRequest(client, "blocker", json.RawMessage(`{}`)))
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ordinary cancellation error = %v, want context.Canceled", err)
		}
		if strings.Contains(err.Error(), "private caller detail") {
			t.Fatalf("ordinary cancellation disclosed the raw cause: %v", err)
		}
	})

	t.Run("expired deadline context", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		_, err := client.Call(ctx, workspaceRequest(client, "blocker", json.RawMessage(`{}`)))
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expired deadline error = %v, want DeadlineExceeded", err)
		}
	})

	if calls := tool.calls.Load(); calls != 0 {
		t.Fatalf("pre-send cancellations ran the tool %d times, want 0", calls)
	}
}

type remoteIdleCloseGate struct {
	base        *http.Transport
	entered     chan struct{}
	release     chan struct{}
	once        sync.Once
	releaseOnce sync.Once
}

func newRemoteIdleCloseGate(base *http.Transport) *remoteIdleCloseGate {
	return &remoteIdleCloseGate{base: base, entered: make(chan struct{}), release: make(chan struct{})}
}

func (g *remoteIdleCloseGate) RoundTrip(r *http.Request) (*http.Response, error) {
	return g.base.RoundTrip(r)
}

func (g *remoteIdleCloseGate) CloseIdleConnections() {
	g.once.Do(func() { close(g.entered) })
	<-g.release
}

func (g *remoteIdleCloseGate) releaseNow() { g.releaseOnce.Do(func() { close(g.release) }) }

func TestRemoteWorkspaceGraceExpiryCallbackJoined(t *testing.T) {
	flushStarted := make(chan struct{})
	cancelHandled := make(chan struct{})
	serverAborted := make(chan struct{})
	var flushOnce, cancelOnce, abortOnce sync.Once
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
			flushOnce.Do(func() { close(flushStarted) })
			<-r.Context().Done()
			abortOnce.Do(func() { close(serverAborted) })
		case protocol.RouteCancel:
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", protocol.ContentTypeJSON)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			cancelOnce.Do(func() { close(cancelHandled) })
		}
	})
	capture := newCaptureTransport(t, addr)
	t.Cleanup(capture.close)
	gate := newRemoteIdleCloseGate(capture.base)
	defer gate.releaseNow()
	t.Cleanup(gate.releaseNow)

	d := integrationDialer(integrationCredEnv, integrationCredential)
	remote.SetTestTransport(d, gate)
	remote.SetCancelTimingForTest(d, 100*time.Millisecond, 2*time.Second)
	client, err := d.Dial(context.Background(), core.WorkspaceTarget{
		Name: "joinbox", Address: addr, CredentialEnv: integrationCredEnv,
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan callOutcome, 1)
	go func() {
		res, err := client.Call(ctx, core.WorkspaceRequest{Workspace: "joinbox", Root: "/root", Tool: "read", Arguments: json.RawMessage(`{"path":"a"}`)})
		done <- callOutcome{res: res, err: err}
	}()
	awaitRemoteSignal(t, flushStarted, "the partially flushed response", 5*time.Second)
	cancel()
	awaitRemoteSignal(t, cancelHandled, "the acknowledged cancel during flush", 5*time.Second)
	awaitRemoteSignal(t, gate.entered, "the grace expiry entering CloseIdleConnections", 5*time.Second)
	select {
	case out := <-done:
		t.Fatalf("Call returned while the grace expiry callback was blocked in CloseIdleConnections: %+v", out)
	case <-time.After(200 * time.Millisecond):
	}
	gate.releaseNow()
	out := awaitRemoteSignal(t, done, "the grace-joined call", 5*time.Second)
	if !errors.Is(out.err, context.Canceled) {
		t.Fatalf("grace-joined error = %v, want context.Canceled", out.err)
	}
	awaitRemoteSignal(t, serverAborted, "the server observing the aborted original request", 5*time.Second)
}
