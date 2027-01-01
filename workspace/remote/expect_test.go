//go:build linux

package remote_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sdougbrown/poo/core"
	"github.com/sdougbrown/poo/workspace/protocol"
	"github.com/sdougbrown/poo/workspace/remote"
)

type rawHTTPConn struct {
	conn net.Conn
	br   *bufio.Reader
	stop <-chan struct{}
}

type rawHTTPServer struct {
	ln    net.Listener
	addr  string
	stop  chan struct{}
	once  sync.Once
	mu    sync.Mutex
	conns []net.Conn
	wg    sync.WaitGroup
}

func startRawHTTPServer(t *testing.T, handle func(*rawHTTPConn, *http.Request) bool) *rawHTTPServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening for the raw test server: %v", err)
	}
	s := &rawHTTPServer{ln: ln, addr: "tcp://" + ln.Addr().String(), stop: make(chan struct{})}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.conns = append(s.conns, conn)
			s.mu.Unlock()
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				defer conn.Close()
				br := bufio.NewReader(conn)
				for {
					req, err := http.ReadRequest(br)
					if err != nil {
						return
					}
					keep := handle(&rawHTTPConn{conn: conn, br: br, stop: s.stop}, req)
					_ = req.Body.Close()
					if !keep {
						return
					}
				}
			}()
		}
	}()
	t.Cleanup(s.close)
	return s
}

func (s *rawHTTPServer) close() {
	s.once.Do(func() {
		close(s.stop)
		_ = s.ln.Close()
		s.mu.Lock()
		for _, conn := range s.conns {
			_ = conn.Close()
		}
		s.mu.Unlock()
		s.wg.Wait()
	})
}

func writeRawJSON(conn net.Conn, status int, body []byte) error {
	head := fmt.Sprintf("HTTP/1.1 %d %s\r\nContent-Type: %s\r\nContent-Length: %d\r\n\r\n",
		status, http.StatusText(status), protocol.ContentTypeJSON, len(body))
	if _, err := conn.Write([]byte(head)); err != nil {
		return err
	}
	_, err := conn.Write(body)
	return err
}

func rawCallResponse(t *testing.T) []byte {
	t.Helper()
	answer, err := protocol.Encode(protocol.CallResponse{Result: protocol.Result{Text: "approved"}}, protocol.MaxResponseBytes)
	if err != nil {
		t.Fatalf("encoding call response: %v", err)
	}
	return answer
}

func rawErrorResponse(t *testing.T, message string) []byte {
	t.Helper()
	body, err := protocol.Encode(protocol.ErrorResponse{Message: message}, protocol.MaxResponseBytes)
	if err != nil {
		t.Fatalf("encoding error response: %v", err)
	}
	return body
}

func rawDialTransport(addrStr string, expectTimeout time.Duration) *http.Transport {
	parsed, err := protocol.ParseAddress(addrStr)
	if err != nil {
		panic(err)
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	return &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp", parsed.Target)
		},
		ExpectContinueTimeout: expectTimeout,
	}
}

func dialRawRemote(t *testing.T, addrStr string, d *remote.Dialer) core.WorkspaceClient {
	t.Helper()
	client, err := d.Dial(context.Background(), core.WorkspaceTarget{
		Name: "ws", Address: addrStr, CredentialEnv: integrationCredEnv,
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestRemoteWorkspaceExpectContinueBodyGate(t *testing.T) {
	t.Run("no tool body before 100 continue", func(t *testing.T) {
		callBody := rawCallResponse(t)
		infoBody := infoJSON("/root")
		notFound := rawErrorResponse(t, "workspace host: route not found")
		headers := make(chan string, 1)
		bodyBefore := make(chan []byte, 1)
		bodyAfter := make(chan []byte, 1)
		release100 := make(chan struct{})
		var callOnce sync.Once
		srv := startRawHTTPServer(t, func(rc *rawHTTPConn, req *http.Request) bool {
			switch req.URL.Path {
			case protocol.RouteInfo:
				_, _ = io.Copy(io.Discard, req.Body)
				_ = writeRawJSON(rc.conn, http.StatusOK, infoBody)
				return true
			case protocol.RouteCall:
				callOnce.Do(func() { headers <- req.Header.Get("Expect") })
				if req.Header.Get("Expect") != "100-continue" {
					data, _ := io.ReadAll(req.Body)
					bodyBefore <- data
					return false
				}
				bodyCh := make(chan []byte, 1)
				go func() {
					data, _ := io.ReadAll(req.Body)
					bodyCh <- data
				}()
				select {
				case data := <-bodyCh:
					bodyBefore <- data
					return false
				case <-release100:
					if _, err := rc.conn.Write([]byte("HTTP/1.1 100 Continue\r\n\r\n")); err != nil {
						return false
					}
					select {
					case data := <-bodyCh:
						bodyAfter <- data
						_ = writeRawJSON(rc.conn, http.StatusOK, callBody)
					case <-rc.stop:
					}
					return false
				case <-rc.stop:
					_ = rc.conn.Close()
					<-bodyCh
					return false
				}
			default:
				_ = writeRawJSON(rc.conn, http.StatusNotFound, notFound)
				return true
			}
		})
		client := dialRawRemote(t, srv.addr, integrationDialer(integrationCredEnv, integrationCredential))
		done := make(chan callOutcome, 1)
		go func() {
			res, err := client.Call(context.Background(), workspaceRequest(client, "read", json.RawMessage(`{"path":"a"}`)))
			done <- callOutcome{res: res, err: err}
		}()
		expect := awaitRemoteSignal(t, headers, "the call request headers", 5*time.Second)
		if expect != "100-continue" {
			t.Fatalf("call Expect header = %q, want 100-continue", expect)
		}
		select {
		case data := <-bodyBefore:
			t.Fatalf("client sent %d body bytes before 100 Continue", len(data))
		case <-time.After(150 * time.Millisecond):
		}
		close(release100)
		out := awaitRemoteSignal(t, done, "the approved call", 5*time.Second)
		if out.err != nil {
			t.Fatalf("approved call error: %v", out.err)
		}
		if out.res.Text != "approved" {
			t.Fatalf("approved call result = %+v, want approved", out.res)
		}
		body := awaitRemoteSignal(t, bodyAfter, "the body sent after 100 Continue", 5*time.Second)
		var call protocol.CallRequest
		if err := protocol.Decode(bytes.NewReader(body), protocol.MaxRequestBytes, &call); err != nil {
			t.Fatalf("decoding the approved call body: %v", err)
		}
		if call.Tool != "read" {
			t.Fatalf("approved call tool = %q, want read", call.Tool)
		}
	})

	t.Run("cancellation before 100 sends no body", func(t *testing.T) {
		infoBody := infoJSON("/root")
		notFound := rawErrorResponse(t, "workspace host: call not found")
		routeNotFound := rawErrorResponse(t, "workspace host: route not found")
		headers := make(chan string, 1)
		bodySeen := make(chan []byte, 1)
		cancelStatuses := make(chan int, 1)
		releaseHandler := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseHandler) }) }
		var callOnce sync.Once
		srv := startRawHTTPServer(t, func(rc *rawHTTPConn, req *http.Request) bool {
			switch req.URL.Path {
			case protocol.RouteInfo:
				_, _ = io.Copy(io.Discard, req.Body)
				_ = writeRawJSON(rc.conn, http.StatusOK, infoBody)
				return true
			case protocol.RouteCall:
				callOnce.Do(func() { headers <- req.Header.Get("Expect") })
				bodyCh := make(chan []byte, 1)
				go func() {
					data, _ := io.ReadAll(req.Body)
					bodyCh <- data
				}()
				select {
				case data := <-bodyCh:
					if len(data) > 0 {
						bodySeen <- data
						return false
					}
					select {
					case <-releaseHandler:
					case <-rc.stop:
					}
					return false
				case <-releaseHandler:
					_ = rc.conn.Close()
					<-bodyCh
					return false
				case <-rc.stop:
					_ = rc.conn.Close()
					<-bodyCh
					return false
				}
			case protocol.RouteCancel:
				_, _ = io.Copy(io.Discard, req.Body)
				cancelStatuses <- http.StatusNotFound
				_ = writeRawJSON(rc.conn, http.StatusNotFound, notFound)
				return false
			default:
				_ = writeRawJSON(rc.conn, http.StatusNotFound, routeNotFound)
				return true
			}
		})
		client := dialRawRemote(t, srv.addr, integrationDialer(integrationCredEnv, integrationCredential))
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan callOutcome, 1)
		go func() {
			res, err := client.Call(ctx, workspaceRequest(client, "read", json.RawMessage(`{"path":"a"}`)))
			done <- callOutcome{res: res, err: err}
		}()
		expect := awaitRemoteSignal(t, headers, "the withheld call headers", 5*time.Second)
		if expect != "100-continue" {
			t.Fatalf("call Expect header = %q, want 100-continue", expect)
		}
		select {
		case data := <-bodySeen:
			t.Fatalf("client sent %d body bytes before 100 Continue", len(data))
		case <-time.After(150 * time.Millisecond):
		}
		cancel()
		status := awaitRemoteSignal(t, cancelStatuses, "the cancellation response", 5*time.Second)
		if status != http.StatusNotFound {
			t.Fatalf("cancel status = %d, want 404", status)
		}
		out := awaitRemoteSignal(t, done, "the cancelled pre-100 call", 5*time.Second)
		if !errors.Is(out.err, context.Canceled) {
			t.Fatalf("pre-100 cancel error = %v, want context.Canceled", out.err)
		}
		select {
		case data := <-bodySeen:
			t.Fatalf("client sent %d body bytes after cancellation before 100 Continue", len(data))
		default:
		}
		release()
	})

	t.Run("transport fallback after ExpectContinueTimeout sends no body", func(t *testing.T) {
		callBody := rawCallResponse(t)
		infoBody := infoJSON("/root")
		notFound := rawErrorResponse(t, "workspace host: route not found")
		headers := make(chan string, 1)
		bodyBefore := make(chan []byte, 1)
		bodyAfter := make(chan []byte, 1)
		release100 := make(chan struct{})
		var callOnce sync.Once
		srv := startRawHTTPServer(t, func(rc *rawHTTPConn, req *http.Request) bool {
			switch req.URL.Path {
			case protocol.RouteInfo:
				_, _ = io.Copy(io.Discard, req.Body)
				_ = writeRawJSON(rc.conn, http.StatusOK, infoBody)
				return true
			case protocol.RouteCall:
				callOnce.Do(func() { headers <- req.Header.Get("Expect") })
				if req.Header.Get("Expect") != "100-continue" {
					data, _ := io.ReadAll(req.Body)
					bodyBefore <- data
					return false
				}
				bodyCh := make(chan []byte, 1)
				go func() {
					data, _ := io.ReadAll(req.Body)
					bodyCh <- data
				}()
				select {
				case data := <-bodyCh:
					bodyBefore <- data
					return false
				case <-release100:
					if _, err := rc.conn.Write([]byte("HTTP/1.1 100 Continue\r\n\r\n")); err != nil {
						return false
					}
					select {
					case data := <-bodyCh:
						bodyAfter <- data
						_ = writeRawJSON(rc.conn, http.StatusOK, callBody)
					case <-rc.stop:
					}
					return false
				case <-rc.stop:
					_ = rc.conn.Close()
					<-bodyCh
					return false
				}
			default:
				_ = writeRawJSON(rc.conn, http.StatusNotFound, notFound)
				return true
			}
		})
		d := integrationDialer(integrationCredEnv, integrationCredential)
		remote.SetTestTransport(d, rawDialTransport(srv.addr, 50*time.Millisecond))
		client := dialRawRemote(t, srv.addr, d)
		done := make(chan callOutcome, 1)
		go func() {
			res, err := client.Call(context.Background(), workspaceRequest(client, "read", json.RawMessage(`{"path":"a"}`)))
			done <- callOutcome{res: res, err: err}
		}()
		expect := awaitRemoteSignal(t, headers, "the call request headers", 5*time.Second)
		if expect != "100-continue" {
			t.Fatalf("call Expect header = %q, want 100-continue", expect)
		}
		select {
		case data := <-bodyBefore:
			t.Fatalf("transport fallback sent %d body bytes before 100 Continue", len(data))
		case <-time.After(250 * time.Millisecond):
		}
		close(release100)
		out := awaitRemoteSignal(t, done, "the fallback-approved call", 5*time.Second)
		if out.err != nil {
			t.Fatalf("fallback-approved call error: %v", out.err)
		}
		if out.res.Text != "approved" {
			t.Fatalf("fallback-approved call result = %+v, want approved", out.res)
		}
		body := awaitRemoteSignal(t, bodyAfter, "the body sent after the late 100 Continue", 5*time.Second)
		if len(body) == 0 {
			t.Fatal("approved call body was empty")
		}
	})
}

type remoteProbeTool struct {
	name     string
	marker   string
	prepared atomic.Int32
	called   atomic.Int32
}

func (p *remoteProbeTool) Spec() core.ToolSpec { return core.ToolSpec{Name: p.name} }
func (p *remoteProbeTool) Prepare(json.RawMessage, core.PrepareEnv) (core.Prepared, error) {
	p.prepared.Add(1)
	if err := os.WriteFile(p.marker, []byte("prepared"), 0o600); err != nil {
		return nil, err
	}
	return remoteGatePrepared{name: p.name}, nil
}
func (p *remoteProbeTool) Call(context.Context, core.Prepared, core.ToolEnv) (core.ToolResult, error) {
	p.called.Add(1)
	if err := os.WriteFile(p.marker, []byte("called"), 0o600); err != nil {
		return core.ToolResult{}, err
	}
	return core.ToolResult{Text: "probe-ran"}, nil
}

type preHandlerHoldTransport struct {
	base           http.RoundTripper
	expectHeader   chan string
	held           chan struct{}
	release        chan struct{}
	releaseOnce    sync.Once
	holdOnce       sync.Once
	cancelStatuses chan int
	forwardedErr   chan error
}

func newPreHandlerHoldTransport(base http.RoundTripper) *preHandlerHoldTransport {
	return &preHandlerHoldTransport{
		base:           base,
		expectHeader:   make(chan string, 1),
		held:           make(chan struct{}),
		release:        make(chan struct{}),
		cancelStatuses: make(chan int, 1),
		forwardedErr:   make(chan error, 1),
	}
}

func (h *preHandlerHoldTransport) releaseNow() {
	h.releaseOnce.Do(func() { close(h.release) })
}

func (h *preHandlerHoldTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	switch r.URL.Path {
	case protocol.RouteCall:
		first := false
		h.holdOnce.Do(func() { first = true })
		if first {
			h.expectHeader <- r.Header.Get("Expect")
			close(h.held)
			<-h.release
			clone := r.Clone(context.WithoutCancel(r.Context()))
			resp, err := h.base.RoundTrip(clone)
			h.forwardedErr <- err
			return resp, err
		}
		return h.base.RoundTrip(r)
	case protocol.RouteCancel:
		resp, err := h.base.RoundTrip(r)
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		select {
		case h.cancelStatuses <- status:
		default:
		}
		return resp, err
	default:
		return h.base.RoundTrip(r)
	}
}

func TestRemoteWorkspacePreHandlerCancelOvertakeGate(t *testing.T) {
	t.Run("healthy held call completes", func(t *testing.T) {
		root := t.TempDir()
		marker := filepath.Join(root, "probe-marker")
		probe := &remoteProbeTool{name: "probe", marker: marker}
		h := startStubHost(t, root, map[string]core.Tool{"probe": probe}, nil)
		base := hostBaseTransport(t, h)
		transport := newPreHandlerHoldTransport(base)
		t.Cleanup(transport.releaseNow)
		client := dialRemoteWorkspaceWithTransport(t, h, transport)

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		done := make(chan callOutcome, 1)
		go func() {
			res, err := client.Call(ctx, workspaceRequest(client, "probe", json.RawMessage(`{}`)))
			done <- callOutcome{res: res, err: err}
		}()
		expect := awaitRemoteSignal(t, transport.expectHeader, "the held healthy call Expect header", 5*time.Second)
		if expect != "100-continue" {
			t.Fatalf("held healthy call Expect header = %q, want 100-continue", expect)
		}
		transport.releaseNow()
		if err := awaitRemoteSignal(t, transport.forwardedErr, "the forwarded healthy held request", 10*time.Second); err != nil {
			t.Fatalf("forwarded healthy held request error: %v", err)
		}
		out := awaitRemoteSignal(t, done, "the healthy held call", 10*time.Second)
		if out.err != nil {
			t.Fatalf("healthy held call error: %v", out.err)
		}
		if out.res.Text != "probe-ran" {
			t.Fatalf("healthy held call result = %+v, want probe-ran", out.res)
		}
		if probe.prepared.Load() != 1 || probe.called.Load() != 1 {
			t.Fatalf("healthy held call prepared=%d called=%d, want 1/1", probe.prepared.Load(), probe.called.Load())
		}
		if content, err := os.ReadFile(marker); err != nil || string(content) != "called" {
			t.Fatalf("healthy held call marker = %q, %v; want called", content, err)
		}
	})

	t.Run("cancelled overtake runs no tool and a later call succeeds", func(t *testing.T) {
		root := t.TempDir()
		marker := filepath.Join(root, "probe-marker")
		probe := &remoteProbeTool{name: "probe", marker: marker}
		h := startStubHost(t, root, map[string]core.Tool{"probe": probe}, nil)
		base := hostBaseTransport(t, h)
		transport := newPreHandlerHoldTransport(base)
		t.Cleanup(transport.releaseNow)
		client := dialRemoteWorkspaceWithTransport(t, h, transport)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan callOutcome, 1)
		go func() {
			res, err := client.Call(ctx, workspaceRequest(client, "probe", json.RawMessage(`{}`)))
			done <- callOutcome{res: res, err: err}
		}()
		expect := awaitRemoteSignal(t, transport.expectHeader, "the held call Expect header", 5*time.Second)
		if expect != "100-continue" {
			t.Fatalf("held call Expect header = %q, want 100-continue", expect)
		}
		cancel()
		status := awaitRemoteSignal(t, transport.cancelStatuses, "the overtaking cancel status", 5*time.Second)
		if status != http.StatusNotFound {
			t.Fatalf("overtaking cancel status = %d, want 404", status)
		}
		transport.releaseNow()
		_ = awaitRemoteSignal(t, transport.forwardedErr, "the released held request", 10*time.Second)
		out := awaitRemoteSignal(t, done, "the cancelled overtaken call", 5*time.Second)
		if !errors.Is(out.err, context.Canceled) {
			t.Fatalf("overtaken call error = %v, want context.Canceled", out.err)
		}
		if probe.prepared.Load() != 0 || probe.called.Load() != 0 {
			t.Fatalf("overtaken call ran the tool: prepared=%d called=%d", probe.prepared.Load(), probe.called.Load())
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("overtaken call wrote its marker: %v", err)
		}

		control := callRemoteBounded(t, client, "the healthy call after the cancelled overtake", workspaceRequest(client, "probe", json.RawMessage(`{}`)))
		if control.err != nil {
			t.Fatalf("healthy call after the cancelled overtake: %v", control.err)
		}
		if control.res.Text != "probe-ran" {
			t.Fatalf("healthy call after the cancelled overtake result = %+v, want probe-ran", control.res)
		}
		if probe.prepared.Load() != 1 || probe.called.Load() != 1 {
			t.Fatalf("healthy call after the cancelled overtake prepared=%d called=%d, want 1/1", probe.prepared.Load(), probe.called.Load())
		}
		if content, err := os.ReadFile(marker); err != nil || string(content) != "called" {
			t.Fatalf("healthy call after the cancelled overtake marker = %q, %v; want called", content, err)
		}
	})
}

type bodyReadSignalTransport struct {
	base     http.RoundTripper
	readSeen chan struct{}
	once     sync.Once
}

func (t *bodyReadSignalTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path == protocol.RouteCall {
		r.Body = &signalReadBody{
			inner:  r.Body,
			onRead: func() { t.once.Do(func() { close(t.readSeen) }) },
		}
	}
	return t.base.RoundTrip(r)
}

type signalReadBody struct {
	inner  io.ReadCloser
	onRead func()
	once   sync.Once
}

func (b *signalReadBody) Read(p []byte) (int, error) {
	b.once.Do(b.onRead)
	return b.inner.Read(p)
}

func (b *signalReadBody) Close() error { return b.inner.Close() }

func TestRemoteWorkspaceCancelInsideTransportFallback(t *testing.T) {
	infoBody := infoJSON("/root")
	notFound := rawErrorResponse(t, "workspace host: call not found")
	routeNotFound := rawErrorResponse(t, "workspace host: route not found")
	headers := make(chan string, 1)
	cancelStatus := make(chan int, 2)
	bodySeen := make(chan []byte, 1)
	var callOnce sync.Once
	var cancelMu sync.Mutex
	cancels := 0
	srv := startRawHTTPServer(t, func(rc *rawHTTPConn, req *http.Request) bool {
		switch req.URL.Path {
		case protocol.RouteInfo:
			_, _ = io.Copy(io.Discard, req.Body)
			_ = writeRawJSON(rc.conn, http.StatusOK, infoBody)
			return true
		case protocol.RouteCall:
			callOnce.Do(func() { headers <- req.Header.Get("Expect") })
			data, _ := io.ReadAll(req.Body)
			bodySeen <- data
			return false
		case protocol.RouteCancel:
			_, _ = io.Copy(io.Discard, req.Body)
			cancelMu.Lock()
			cancels++
			cancelMu.Unlock()
			cancelStatus <- http.StatusNotFound
			_ = writeRawJSON(rc.conn, http.StatusNotFound, notFound)
			return false
		default:
			_ = writeRawJSON(rc.conn, http.StatusNotFound, routeNotFound)
			return true
		}
	})
	signaler := &bodyReadSignalTransport{
		base:     rawDialTransport(srv.addr, time.Second),
		readSeen: make(chan struct{}),
	}
	d := integrationDialer(integrationCredEnv, integrationCredential)
	remote.SetTestTransport(d, signaler)
	client := dialRawRemote(t, srv.addr, d)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan callOutcome, 1)
	go func() {
		res, err := client.Call(ctx, workspaceRequest(client, "read", json.RawMessage(`{"path":"a"}`)))
		done <- callOutcome{res: res, err: err}
	}()
	expect := awaitRemoteSignal(t, headers, "the call request headers", 5*time.Second)
	if expect != "100-continue" {
		t.Fatalf("call Expect header = %q, want 100-continue", expect)
	}
	awaitRemoteSignal(t, signaler.readSeen, "the transport fallback body read", 5*time.Second)
	cancel()
	status := awaitRemoteSignal(t, cancelStatus, "the fallback cancel response", 5*time.Second)
	if status != http.StatusNotFound {
		t.Fatalf("fallback cancel status = %d, want 404", status)
	}
	out := awaitRemoteSignal(t, done, "the cancelled fallback call", 5*time.Second)
	if !errors.Is(out.err, context.Canceled) {
		t.Fatalf("fallback cancel error = %v, want context.Canceled", out.err)
	}
	data := awaitRemoteSignal(t, bodySeen, "the server call body completion", 5*time.Second)
	if len(data) != 0 {
		t.Fatalf("the cancelled fallback call sent %d tool body bytes", len(data))
	}
	cancelMu.Lock()
	got := cancels
	cancelMu.Unlock()
	if got != 1 {
		t.Fatalf("cancel POST count = %d, want 1", got)
	}
}

// delayedAfterContext forwards Done and Err to the caller while delaying the
// context.AfterFunc handoff behind a release gate. A caller can therefore
// observe cancellation before its callback is allowed to start.
type delayedAfterContext struct {
	base      context.Context
	done      chan struct{}
	gate      chan struct{}
	afterDone chan struct{}

	releaseOnce sync.Once
	mu          sync.Mutex
	stopped     bool
	started     bool
}

func newDelayedAfterContext(base context.Context) *delayedAfterContext {
	c := &delayedAfterContext{
		base:      base,
		done:      make(chan struct{}),
		gate:      make(chan struct{}),
		afterDone: make(chan struct{}),
	}
	go func() {
		<-base.Done()
		close(c.done)
	}()
	return c
}

func (c *delayedAfterContext) Deadline() (time.Time, bool) { return c.base.Deadline() }
func (c *delayedAfterContext) Done() <-chan struct{}       { return c.done }
func (c *delayedAfterContext) Err() error                  { return c.base.Err() }
func (c *delayedAfterContext) Value(key any) any           { return c.base.Value(key) }

func (c *delayedAfterContext) AfterFunc(f func()) func() bool {
	go func() {
		defer close(c.afterDone)
		<-c.base.Done()
		<-c.gate
		c.mu.Lock()
		if c.stopped {
			c.mu.Unlock()
			return
		}
		c.started = true
		c.mu.Unlock()
		f()
	}()
	return func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.started {
			return false
		}
		c.stopped = true
		return true
	}
}

func (c *delayedAfterContext) release() {
	c.releaseOnce.Do(func() { close(c.gate) })
}

func (c *delayedAfterContext) callbackStarted() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.started
}

type observedCancelRequest struct {
	method    string
	auth      string
	callID    string
	decodeErr error
}

func observeCancelRequest(req *http.Request) observedCancelRequest {
	body, _ := io.ReadAll(req.Body)
	var payload protocol.CancelRequest
	decodeErr := protocol.Decode(bytes.NewReader(body), protocol.MaxRequestBytes, &payload)
	return observedCancelRequest{
		method:    req.Method,
		auth:      req.Header.Get(protocol.HeaderAuthorization),
		callID:    payload.CallID,
		decodeErr: decodeErr,
	}
}

type delayedCancelFixture struct {
	srv      *rawHTTPServer
	bodySeen chan []byte
	cancels  chan observedCancelRequest
}

func startDelayedCancelServer(t *testing.T, hangCancel bool) *delayedCancelFixture {
	t.Helper()
	infoBody := infoJSON("/root")
	notFound := rawErrorResponse(t, "workspace host: call not found")
	routeNotFound := rawErrorResponse(t, "workspace host: route not found")
	f := &delayedCancelFixture{
		bodySeen: make(chan []byte, 1),
		cancels:  make(chan observedCancelRequest, 16),
	}
	f.srv = startRawHTTPServer(t, func(rc *rawHTTPConn, req *http.Request) bool {
		switch req.URL.Path {
		case protocol.RouteInfo:
			_, _ = io.Copy(io.Discard, req.Body)
			_ = writeRawJSON(rc.conn, http.StatusOK, infoBody)
			return true
		case protocol.RouteCall:
			data, _ := io.ReadAll(req.Body)
			f.bodySeen <- data
			return false
		case protocol.RouteCancel:
			f.cancels <- observeCancelRequest(req)
			if hangCancel {
				<-rc.stop
				return false
			}
			_ = writeRawJSON(rc.conn, http.StatusNotFound, notFound)
			return false
		default:
			_ = writeRawJSON(rc.conn, http.StatusNotFound, routeNotFound)
			return true
		}
	})
	return f
}

func exerciseDelayedPropagationCancel(t *testing.T, f *delayedCancelFixture, tweak func(*remote.Dialer)) {
	t.Helper()
	signaler := &bodyReadSignalTransport{
		base:     rawDialTransport(f.srv.addr, time.Second),
		readSeen: make(chan struct{}),
	}
	d := integrationDialer(integrationCredEnv, integrationCredential)
	remote.SetTestTransport(d, signaler)
	if tweak != nil {
		tweak(d)
	}
	client := dialRawRemote(t, f.srv.addr, d)

	base, cancelBase := context.WithCancelCause(context.Background())
	defer cancelBase(nil)
	ctx := newDelayedAfterContext(base)
	t.Cleanup(ctx.release)
	done := make(chan callOutcome, 1)
	go func() {
		res, err := client.Call(ctx, workspaceRequest(client, "read", json.RawMessage(`{"path":"a"}`)))
		done <- callOutcome{res: res, err: err}
	}()
	awaitRemoteSignal(t, signaler.readSeen, "the transport fallback body read", 5*time.Second)
	cancelBase(context.DeadlineExceeded)
	out := awaitRemoteSignal(t, done, "the delayed-propagation call", 5*time.Second)
	if !errors.Is(out.err, context.DeadlineExceeded) {
		t.Fatalf("delayed-propagation call error = %v, want context.DeadlineExceeded", out.err)
	}
	entry := awaitRemoteSignal(t, f.cancels, "the authenticated cancel POST", 5*time.Second)
	if entry.method != http.MethodPost {
		t.Fatalf("cancel method = %q, want POST", entry.method)
	}
	if entry.auth != protocol.AuthorizationHeader(integrationCredential) {
		t.Fatalf("cancel authorization = %q, want the workspace credential", entry.auth)
	}
	if entry.decodeErr != nil {
		t.Fatalf("decoding the cancel body: %v", entry.decodeErr)
	}
	if len(entry.callID) != 32 {
		t.Fatalf("cancel call id = %q, want 32 hex characters", entry.callID)
	}
	if _, err := hex.DecodeString(entry.callID); err != nil {
		t.Fatalf("cancel call id = %q, want hex: %v", entry.callID, err)
	}
	data := awaitRemoteSignal(t, f.bodySeen, "the server call body completion", 5*time.Second)
	if len(data) != 0 {
		t.Fatalf("delayed-propagation call sent %d tool body bytes", len(data))
	}
	ctx.release()
	awaitRemoteSignal(t, ctx.afterDone, "the delayed AfterFunc handoff", 5*time.Second)
	if ctx.callbackStarted() {
		t.Fatal("the delayed cancel callback started after the watcher was stopped")
	}
	select {
	case extra := <-f.cancels:
		t.Fatalf("duplicate cancel POST observed: %+v", extra)
	default:
	}
}

func TestRemoteWorkspaceCancelDelayedPropagation(t *testing.T) {
	t.Run("live server receives one authenticated cancel", func(t *testing.T) {
		f := startDelayedCancelServer(t, false)
		exerciseDelayedPropagationCancel(t, f, nil)
	})

	t.Run("hanging cancel transport stays bounded", func(t *testing.T) {
		f := startDelayedCancelServer(t, true)
		exerciseDelayedPropagationCancel(t, f, func(d *remote.Dialer) {
			remote.SetCancelTimingForTest(d, 400*time.Millisecond, 250*time.Millisecond)
		})
	})
}

type handshakeDeadlineServer struct {
	srv          *rawHTTPServer
	headerAt     chan time.Time
	expectHeader chan string
	bodyCh       chan []byte
	approvalDone chan struct{}
}

func startHandshakeDeadlineServer(t *testing.T, approvalDelay time.Duration) *handshakeDeadlineServer {
	t.Helper()
	callBody := rawCallResponse(t)
	infoBody := infoJSON("/root")
	routeNotFound := rawErrorResponse(t, "workspace host: route not found")
	hs := &handshakeDeadlineServer{
		headerAt:     make(chan time.Time, 1),
		expectHeader: make(chan string, 1),
		bodyCh:       make(chan []byte, 1),
		approvalDone: make(chan struct{}, 1),
	}
	hs.srv = startRawHTTPServer(t, func(rc *rawHTTPConn, req *http.Request) bool {
		switch req.URL.Path {
		case protocol.RouteInfo:
			_, _ = io.Copy(io.Discard, req.Body)
			_ = writeRawJSON(rc.conn, http.StatusOK, infoBody)
			return true
		case protocol.RouteCall:
			hs.headerAt <- time.Now()
			hs.expectHeader <- req.Header.Get("Expect")
			bodyRead := make(chan []byte, 1)
			go func() {
				data, _ := io.ReadAll(req.Body)
				bodyRead <- data
			}()
			if approvalDelay > 0 {
				timer := time.NewTimer(approvalDelay)
				select {
				case <-timer.C:
				case <-rc.stop:
					timer.Stop()
				}
				_, _ = rc.conn.Write([]byte("HTTP/1.1 100 Continue\r\n\r\n"))
				hs.approvalDone <- struct{}{}
			}
			select {
			case data := <-bodyRead:
				hs.bodyCh <- data
				if len(data) > 0 {
					_ = writeRawJSON(rc.conn, http.StatusOK, callBody)
				}
			case <-rc.stop:
				_ = rc.conn.Close()
				hs.bodyCh <- <-bodyRead
			}
			return false
		default:
			_ = writeRawJSON(rc.conn, http.StatusNotFound, routeNotFound)
			return true
		}
	})
	return hs
}

func TestRemoteWorkspaceExpectContinueHandshakeDeadline(t *testing.T) {
	t.Run("approval at 1.5s succeeds", func(t *testing.T) {
		t.Parallel()
		const approval = 1500 * time.Millisecond
		hs := startHandshakeDeadlineServer(t, approval)
		client := dialRawRemote(t, hs.srv.addr, integrationDialer(integrationCredEnv, integrationCredential))
		done := make(chan callOutcome, 1)
		go func() {
			res, err := client.Call(context.Background(), workspaceRequest(client, "read", json.RawMessage(`{"path":"a"}`)))
			done <- callOutcome{res: res, err: err}
		}()
		headerAt := awaitRemoteSignal(t, hs.headerAt, "the call headers", 5*time.Second)
		if expect := awaitRemoteSignal(t, hs.expectHeader, "the call Expect header", 5*time.Second); expect != "100-continue" {
			t.Fatalf("call Expect header = %q, want 100-continue", expect)
		}
		out := awaitRemoteSignal(t, done, "the 1.5s-approved call", 10*time.Second)
		if out.err != nil {
			t.Fatalf("1.5s-approved call error: %v", out.err)
		}
		if out.res.Text != "approved" {
			t.Fatalf("1.5s-approved result = %+v, want approved", out.res)
		}
		if elapsed := time.Since(headerAt); elapsed < approval {
			t.Fatalf("approved call completed in %v, before the %v approval", elapsed, approval)
		}
		body := awaitRemoteSignal(t, hs.bodyCh, "the approved call body", 5*time.Second)
		if len(body) == 0 {
			t.Fatal("approved call sent no body after 100 Continue")
		}
	})

	t.Run("silence fails at the 5s pre-body deadline", func(t *testing.T) {
		t.Parallel()
		hs := startHandshakeDeadlineServer(t, 0)
		client := dialRawRemote(t, hs.srv.addr, integrationDialer(integrationCredEnv, integrationCredential))
		done := make(chan callOutcome, 1)
		go func() {
			res, err := client.Call(context.Background(), workspaceRequest(client, "read", json.RawMessage(`{"path":"a"}`)))
			done <- callOutcome{res: res, err: err}
		}()
		headerAt := awaitRemoteSignal(t, hs.headerAt, "the call headers", 5*time.Second)
		out := awaitRemoteSignal(t, done, "the silent-server call", 8*time.Second)
		elapsed := time.Since(headerAt)
		if out.err == nil || !errors.Is(out.err, remote.ErrProtocol) {
			t.Fatalf("silent-server call error = %v, want ErrProtocol", out.err)
		}
		if elapsed < 4*time.Second || elapsed > 5700*time.Millisecond {
			t.Fatalf("silent-server failure took %v, want about 5s from the headers", elapsed)
		}
		body := awaitRemoteSignal(t, hs.bodyCh, "the silent-server body read", 5*time.Second)
		if len(body) != 0 {
			t.Fatalf("silent-server call sent %d body bytes", len(body))
		}
	})

	t.Run("late approval at 5.5s is refused without a body", func(t *testing.T) {
		t.Parallel()
		const approval = 5500 * time.Millisecond
		hs := startHandshakeDeadlineServer(t, approval)
		client := dialRawRemote(t, hs.srv.addr, integrationDialer(integrationCredEnv, integrationCredential))
		done := make(chan callOutcome, 1)
		go func() {
			res, err := client.Call(context.Background(), workspaceRequest(client, "read", json.RawMessage(`{"path":"a"}`)))
			done <- callOutcome{res: res, err: err}
		}()
		headerAt := awaitRemoteSignal(t, hs.headerAt, "the call headers", 5*time.Second)
		out := awaitRemoteSignal(t, done, "the late-approval call", 8*time.Second)
		elapsed := time.Since(headerAt)
		if out.err == nil || !errors.Is(out.err, remote.ErrProtocol) {
			t.Fatalf("late-approval call error = %v, want ErrProtocol", out.err)
		}
		if elapsed > 5700*time.Millisecond {
			t.Fatalf("late-approval call failed after %v, want the 5s pre-body deadline", elapsed)
		}
		awaitRemoteSignal(t, hs.approvalDone, "the late 100 Continue attempt", 5*time.Second)
		body := awaitRemoteSignal(t, hs.bodyCh, "the late-approval body read", 5*time.Second)
		if len(body) != 0 {
			t.Fatalf("late-approval call sent %d body bytes after the deadline", len(body))
		}
	})
}

type lateCloseGateBody struct {
	inner       io.ReadCloser
	entered     chan struct{}
	release     <-chan struct{}
	aborted     func() bool
	abortBefore *atomic.Bool
	once        sync.Once
	finished    chan struct{}
}

func (b *lateCloseGateBody) Read(p []byte) (int, error) { return b.inner.Read(p) }
func (b *lateCloseGateBody) Close() error {
	b.once.Do(func() {
		b.abortBefore.Store(b.aborted())
		close(b.entered)
		<-b.release
		close(b.finished)
	})
	return b.inner.Close()
}

type lateBodyCloseTransport struct {
	callSeen      chan struct{}
	callOnce      sync.Once
	callCtxMu     sync.Mutex
	callCtx       context.Context
	abortBefore   atomic.Bool
	closeEntered  chan struct{}
	closeRelease  chan struct{}
	closeFinished chan struct{}
	releaseOnce   sync.Once
}

func newLateBodyCloseTransport() *lateBodyCloseTransport {
	return &lateBodyCloseTransport{
		callSeen:      make(chan struct{}),
		closeEntered:  make(chan struct{}),
		closeRelease:  make(chan struct{}),
		closeFinished: make(chan struct{}),
	}
}

func (t *lateBodyCloseTransport) releaseNow() {
	t.releaseOnce.Do(func() { close(t.closeRelease) })
}

func (t *lateBodyCloseTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	switch r.URL.Path {
	case protocol.RouteInfo:
		return response(200, infoJSON("/root")), nil
	case protocol.RouteCall:
		t.callCtxMu.Lock()
		t.callCtx = r.Context()
		t.callCtxMu.Unlock()
		t.callOnce.Do(func() { close(t.callSeen) })
		<-r.Context().Done()
		return nil, r.Context().Err()
	case protocol.RouteCancel:
		t.callCtxMu.Lock()
		callCtx := t.callCtx
		t.callCtxMu.Unlock()
		body := &lateCloseGateBody{
			inner:       io.NopCloser(bytes.NewReader([]byte(`{"message":"workspace host: call not found"}`))),
			entered:     t.closeEntered,
			release:     t.closeRelease,
			aborted:     func() bool { return callCtx != nil && callCtx.Err() != nil },
			abortBefore: &t.abortBefore,
			finished:    t.closeFinished,
		}
		return &http.Response{StatusCode: http.StatusNotFound, Header: make(http.Header), Body: body, ContentLength: 0}, nil
	default:
		return response(404, []byte(`{}`)), nil
	}
}

func TestRemoteWorkspaceCancelPendingLateBodyCloseJoined(t *testing.T) {
	transport := newLateBodyCloseTransport()
	t.Cleanup(transport.releaseNow)
	d := integrationDialer(integrationCredEnv, integrationCredential)
	remote.SetTestTransport(d, transport)
	client, err := d.Dial(context.Background(), core.WorkspaceTarget{
		Name: "latebody", Address: "tcp://127.0.0.1:1", CredentialEnv: integrationCredEnv,
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan callOutcome, 1)
	go func() {
		res, err := client.Call(ctx, core.WorkspaceRequest{Workspace: "latebody", Root: "/root", Tool: "read", Arguments: json.RawMessage(`{"path":"a"}`)})
		done <- callOutcome{res: res, err: err}
	}()
	awaitRemoteSignal(t, transport.callSeen, "the pending call request", 5*time.Second)
	cancel()
	awaitRemoteSignal(t, transport.closeEntered, "the late cancel body Close", 5*time.Second)
	if !transport.abortBefore.Load() {
		t.Fatal("the pending request was not aborted before closing the late cancel body")
	}
	select {
	case out := <-done:
		t.Fatalf("Call returned while the late cancel body Close was blocked: %+v", out)
	case <-time.After(200 * time.Millisecond):
	}
	transport.releaseNow()
	out := awaitRemoteSignal(t, done, "the late-body-joined call", 5*time.Second)
	if !errors.Is(out.err, context.Canceled) {
		t.Fatalf("late-body-joined error = %v, want context.Canceled", out.err)
	}
	awaitRemoteSignal(t, transport.closeFinished, "the late cancel body Close completion", 5*time.Second)
}

// checkBarrierContext delegates to a cancellable context and blocks the
// selected Err check behind a bounded release gate, so a test can cancel
// while the call is deciding whether to dispatch.
type checkBarrierContext struct {
	context.Context
	checks      atomic.Int32
	at          int32
	entered     chan struct{}
	release     chan struct{}
	enteredOnce sync.Once
	releaseOnce sync.Once
}

func newCheckBarrierContext(base context.Context, at int32) *checkBarrierContext {
	return &checkBarrierContext{
		Context: base,
		at:      at,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (c *checkBarrierContext) Err() error {
	if c.checks.Add(1) == c.at {
		c.enteredOnce.Do(func() { close(c.entered) })
		select {
		case <-c.release:
		case <-time.After(10 * time.Second):
		}
	}
	return c.Context.Err()
}

func (c *checkBarrierContext) releaseCheck() {
	c.releaseOnce.Do(func() { close(c.release) })
}

// routeCountTransport forwards requests to the live host while counting the
// call and cancel routes that reach it.
type routeCountTransport struct {
	base    http.RoundTripper
	mu      sync.Mutex
	calls   int
	cancels int
}

func newRouteCountTransport(base http.RoundTripper) *routeCountTransport {
	return &routeCountTransport{base: base}
}

func (t *routeCountTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	switch r.URL.Path {
	case protocol.RouteCall:
		t.mu.Lock()
		t.calls++
		t.mu.Unlock()
	case protocol.RouteCancel:
		t.mu.Lock()
		t.cancels++
		t.mu.Unlock()
	}
	return t.base.RoundTrip(r)
}

func (t *routeCountTransport) counts() (calls, cancels int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.calls, t.cancels
}

func TestRemoteWorkspaceCancelCheckBoundary(t *testing.T) {
	rejected := func(t *testing.T, at int32) {
		t.Helper()
		root := t.TempDir()
		marker := filepath.Join(root, "probe-marker")
		probe := &remoteProbeTool{name: "probe", marker: marker}
		h := startStubHost(t, root, map[string]core.Tool{"probe": probe}, nil)
		routes := newRouteCountTransport(hostBaseTransport(t, h))
		client := dialRemoteWorkspaceWithTransport(t, h, routes)

		base, cancelBase := context.WithCancel(context.Background())
		defer cancelBase()
		ctx := newCheckBarrierContext(base, at)
		done := make(chan callOutcome, 1)
		go func() {
			res, err := client.Call(ctx, workspaceRequest(client, "probe", json.RawMessage(`{}`)))
			done <- callOutcome{res: res, err: err}
		}()
		awaitRemoteSignal(t, ctx.entered, "the cancellation check", 5*time.Second)
		cancelBase()
		ctx.releaseCheck()
		out := awaitRemoteSignal(t, done, "the rejected call", 5*time.Second)
		if !errors.Is(out.err, context.Canceled) {
			t.Fatalf("rejected call error = %v, want context.Canceled", out.err)
		}
		calls, cancels := routes.counts()
		if calls != 0 || cancels != 0 {
			t.Fatalf("rejected call routes: calls=%d cancels=%d, want 0/0", calls, cancels)
		}
		if probe.prepared.Load() != 0 || probe.called.Load() != 0 {
			t.Fatalf("rejected call prepared=%d called=%d, want 0/0", probe.prepared.Load(), probe.called.Load())
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("rejected call wrote its marker: %v", err)
		}
	}

	t.Run("entry check cancels without requests", func(t *testing.T) { rejected(t, 1) })
	t.Run("post-encode check cancels without requests", func(t *testing.T) { rejected(t, 2) })
	t.Run("final check cancels without requests", func(t *testing.T) { rejected(t, 3) })

	t.Run("dispatched cancellation sends one authenticated cancel", func(t *testing.T) {
		infoBody := infoJSON("/root")
		notFound := rawErrorResponse(t, "workspace host: call not found")
		routeNotFound := rawErrorResponse(t, "workspace host: route not found")
		callSeen := make(chan struct{})
		var callOnce sync.Once
		bodySeen := make(chan []byte, 1)
		cancels := make(chan observedCancelRequest, 4)
		var mu sync.Mutex
		callCount, cancelCount := 0, 0
		srv := startRawHTTPServer(t, func(rc *rawHTTPConn, req *http.Request) bool {
			switch req.URL.Path {
			case protocol.RouteInfo:
				_, _ = io.Copy(io.Discard, req.Body)
				_ = writeRawJSON(rc.conn, http.StatusOK, infoBody)
				return true
			case protocol.RouteCall:
				mu.Lock()
				callCount++
				mu.Unlock()
				callOnce.Do(func() { close(callSeen) })
				data, _ := io.ReadAll(req.Body)
				bodySeen <- data
				return false
			case protocol.RouteCancel:
				obs := observeCancelRequest(req)
				mu.Lock()
				cancelCount++
				mu.Unlock()
				cancels <- obs
				_ = writeRawJSON(rc.conn, http.StatusNotFound, notFound)
				return false
			default:
				_ = writeRawJSON(rc.conn, http.StatusNotFound, routeNotFound)
				return true
			}
		})
		client := dialRawRemote(t, srv.addr, integrationDialer(integrationCredEnv, integrationCredential))
		base, cancelBase := context.WithCancel(context.Background())
		defer cancelBase()
		ctx := newCheckBarrierContext(base, 3)
		done := make(chan callOutcome, 1)
		go func() {
			res, err := client.Call(ctx, workspaceRequest(client, "read", json.RawMessage(`{"path":"a"}`)))
			done <- callOutcome{res: res, err: err}
		}()
		awaitRemoteSignal(t, ctx.entered, "the final dispatch check", 5*time.Second)
		ctx.releaseCheck()
		awaitRemoteSignal(t, callSeen, "the dispatched call headers", 5*time.Second)
		cancelBase()
		entry := awaitRemoteSignal(t, cancels, "the dispatched cancel POST", 5*time.Second)
		if entry.method != http.MethodPost {
			t.Fatalf("cancel method = %q, want POST", entry.method)
		}
		if entry.auth != protocol.AuthorizationHeader(integrationCredential) {
			t.Fatalf("cancel authorization = %q, want the workspace credential", entry.auth)
		}
		if entry.decodeErr != nil {
			t.Fatalf("decoding the cancel body: %v", entry.decodeErr)
		}
		if len(entry.callID) != 32 {
			t.Fatalf("cancel call id = %q, want 32 hex characters", entry.callID)
		}
		if _, err := hex.DecodeString(entry.callID); err != nil {
			t.Fatalf("cancel call id = %q, want hex: %v", entry.callID, err)
		}
		out := awaitRemoteSignal(t, done, "the cancelled dispatched call", 5*time.Second)
		if !errors.Is(out.err, context.Canceled) {
			t.Fatalf("dispatched cancel error = %v, want context.Canceled", out.err)
		}
		data := awaitRemoteSignal(t, bodySeen, "the server call body completion", 5*time.Second)
		if len(data) != 0 {
			t.Fatalf("dispatched cancellation sent %d tool body bytes", len(data))
		}
		mu.Lock()
		calls, cancelsSeen := callCount, cancelCount
		mu.Unlock()
		if calls != 1 || cancelsSeen != 1 {
			t.Fatalf("dispatched cancellation routes: calls=%d cancels=%d, want 1/1", calls, cancelsSeen)
		}
		select {
		case extra := <-cancels:
			t.Fatalf("duplicate cancel POST observed: %+v", extra)
		default:
		}
	})
}
