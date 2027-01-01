//go:build linux

package remote_test

import (
	"bufio"
	"bytes"
	"context"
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
			clone := r.Clone(context.Background())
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
