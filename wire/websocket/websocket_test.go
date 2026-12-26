package websocket_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	ws "github.com/coder/websocket"
	"github.com/sdougbrown/poo/config"
	"github.com/sdougbrown/poo/config/profile"
	"github.com/sdougbrown/poo/server"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/conformance"
	"github.com/sdougbrown/poo/wire/protocol"
	"github.com/sdougbrown/poo/wire/websocket"
)

const initialize = `{
  "jsonrpc": "2.0", "id": 1, "method": "poo/initialize",
  "params": {"protocol_versions": [1], "client": {"name": "test"}}
}`

func testAuth(_ context.Context, scheme string, credentials json.RawMessage) bool {
	return (scheme == "token" && string(credentials) == `"correct"`) ||
		(scheme == "ticket" && string(credentials) == `{"ticket":"correct"}`)
}

type handshakeFactory struct{ wire.Factory }

func (handshakeFactory) Capabilities() protocol.Capabilities { return protocol.Capabilities{} }
func (handshakeFactory) Profiles() []protocol.ProfileInfo    { return nil }
func (handshakeFactory) DefaultProfile() string              { return "test" }
func (handshakeFactory) Roles() protocol.ModelRoles          { return protocol.ModelRoles{} }

func endpoint(t *testing.T, opts websocket.Options, tls bool) (*httptest.Server, <-chan struct{}) {
	t.Helper()
	if opts.Wire.Factory == nil {
		opts.Wire.Factory = handshakeFactory{}
	}
	if opts.RequestAuthenticator == nil && opts.Authenticator == nil {
		opts.Authenticator = testAuth
	}
	active, cancel := context.WithCancel(t.Context())
	handler, err := websocket.New(active, opts)
	if err != nil {
		t.Fatal(err)
	}
	finished := make(chan struct{}, 8)
	start := httptest.NewServer
	if tls {
		start = httptest.NewTLSServer
	}
	s := start(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r)
		finished <- struct{}{}
	}))
	t.Cleanup(func() { cancel(); s.Close() })
	return s, finished
}

func dial(t *testing.T, srv *httptest.Server, opts *ws.DialOptions) (*ws.Conn, *http.Response, error) {
	t.Helper()
	if opts == nil {
		opts = &ws.DialOptions{}
	}
	opts.HTTPClient = srv.Client()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	c, response, err := ws.Dial(ctx, srv.URL, opts)
	if c != nil {
		t.Cleanup(func() { _ = c.CloseNow() })
	}
	return c, response, err
}

func writeText(t *testing.T, c *ws.Conn, text string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := c.Write(ctx, ws.MessageText, []byte(text)); err != nil {
		t.Fatal(err)
	}
}

func reply(t *testing.T, c *ws.Conn, id string) protocol.Response {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for {
		kind, msg, err := c.Read(ctx)
		if err != nil || kind != ws.MessageText {
			t.Fatalf("reading text reply %s: type %v, error %v", id, kind, err)
		}
		var r protocol.Response
		if err := json.Unmarshal(msg, &r); err != nil || r.JSONRPC != "2.0" {
			t.Fatalf("invalid JSON-RPC message %q: %v", msg, err)
		}
		if string(r.ID) == id {
			return r
		}
		if r.ID != nil {
			t.Fatalf("unexpected response %q, want id %s", msg, id)
		}
	}
}

func success(t *testing.T, c *ws.Conn, id string, request string, result any) {
	t.Helper()
	writeText(t, c, request)
	r := reply(t, c, id)
	if r.Error != nil || len(r.Result) == 0 {
		t.Fatalf("request %s failed: %+v", id, r.Error)
	}
	if result != nil {
		if err := json.Unmarshal(r.Result, result); err != nil {
			t.Fatal(err)
		}
	}
}

func finished(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("handler stayed open")
	}
}

func TestWebSocketHeaderAuthentication(t *testing.T) {
	srv, _ := endpoint(t, websocket.Options{}, true)
	for _, values := range [][]string{nil, {"Bearer wrong"}, {"Bearer correct", "Bearer correct"}} {
		_, resp, err := dial(t, srv, &ws.DialOptions{HTTPHeader: http.Header{"Authorization": values}})
		if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("headers %v: expected HTTP 401 before upgrade, got %v (%v)", values, resp, err)
		}
		var r protocol.Response
		if err := json.NewDecoder(resp.Body).Decode(&r); err != nil || r.Error == nil || r.Error.Data.Code != "unauthenticated" {
			t.Fatalf("headers %v: bad refusal: %+v (%v)", values, r, err)
		}
		_ = resp.Body.Close()
	}
	c, _, err := dial(t, srv, &ws.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer correct"}}})
	if err != nil {
		t.Fatal(err)
	}
	success(t, c, "1", initialize, nil)
}

func TestWebSocketRequestAuthentication(t *testing.T) {
	srv, _ := endpoint(t, websocket.Options{
		RequestAuthenticator: func(_ context.Context, r *http.Request) bool {
			return r.Header.Get("X-Test-Identity") == "owner"
		},
	}, false)
	c, _, err := dial(t, srv, &ws.DialOptions{HTTPHeader: http.Header{"X-Test-Identity": {"owner"}}})
	if err != nil {
		t.Fatal(err)
	}
	success(t, c, "1", initialize, nil)
}

func TestWebSocketRequestAuthenticationRefusal(t *testing.T) {
	for _, tc := range []struct {
		name   string
		header http.Header
	}{
		{name: "no credentials"},
		{name: "bearer ignored", header: http.Header{"Authorization": {"Bearer correct"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seen := make(chan []string, 1)
			srv, _ := endpoint(t, websocket.Options{
				RequestAuthenticator: func(_ context.Context, r *http.Request) bool {
					seen <- r.Header.Values("Authorization")
					return false
				},
			}, false)
			c, resp, err := dial(t, srv, &ws.DialOptions{HTTPHeader: tc.header})
			if c != nil || err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
				t.Fatalf("expected HTTP 403 before upgrade, got %v (%v)", resp, err)
			}
			defer resp.Body.Close()
			if challenge := resp.Header.Values("WWW-Authenticate"); len(challenge) != 0 {
				t.Fatalf("unexpected authentication challenge: %v", challenge)
			}
			var r protocol.Response
			if err := json.NewDecoder(resp.Body).Decode(&r); err != nil || r.JSONRPC != "2.0" || string(r.ID) != "null" ||
				r.Error == nil || r.Error.Data.Code != "unauthenticated" || r.Result != nil {
				t.Fatalf("bad refusal: %+v (%v)", r, err)
			}
			select {
			case headers := <-seen:
				if len(headers) != 0 {
					t.Error("the request authenticator saw the Authorization header")
				}
			default:
				t.Error("the request authenticator was not called")
			}
		})
	}
}

func TestWebSocketRequestAuthenticationDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const timeout = 100 * time.Millisecond
		deadline := time.Now().Add(timeout)
		handler, err := websocket.New(t.Context(), websocket.Options{
			Wire:        wire.Options{Factory: handshakeFactory{}},
			AuthTimeout: timeout,
			RequestAuthenticator: func(ctx context.Context, _ *http.Request) bool {
				select {
				case <-ctx.Done():
					if !errors.Is(ctx.Err(), context.DeadlineExceeded) || !time.Now().Equal(deadline) {
						t.Errorf("auth canceled at %v, want deadline %v: %v", time.Now(), deadline, ctx.Err())
					}
				case <-time.After(2 * timeout):
					t.Error("AuthTimeout did not cancel the request authenticator")
				}
				return true
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/wire", nil))
		if w.Code != http.StatusForbidden || !time.Now().Equal(deadline) {
			t.Fatalf("authentication deadline returned HTTP %d at %v, want 403 at %v", w.Code, time.Now(), deadline)
		}
	})
}

func TestWebSocketShutdownCancelsRequestAuthentication(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		handler, err := websocket.New(ctx, websocket.Options{
			Wire: wire.Options{Factory: handshakeFactory{}},
			RequestAuthenticator: func(ctx context.Context, _ *http.Request) bool {
				stop()
				<-ctx.Done()
				if !errors.Is(ctx.Err(), context.Canceled) {
					t.Errorf("auth context: %v, want cancellation by shutdown", ctx.Err())
				}
				return true
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/wire", nil))
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("authentication during shutdown returned HTTP %d, want 503", w.Code)
		}
	})
}

func TestWebSocketAuthenticatorOptions(t *testing.T) {
	requestAuth := func(context.Context, *http.Request) bool { return true }
	for _, tc := range []struct {
		name string
		opts websocket.Options
		want []string
	}{
		{"both", websocket.Options{Authenticator: testAuth, RequestAuthenticator: requestAuth}, []string{"Authenticator", "RequestAuthenticator"}},
		{"neither", websocket.Options{}, []string{"Authenticator", "RequestAuthenticator"}},
		{"in-band with request auth", websocket.Options{RequestAuthenticator: requestAuth, AllowInBand: true}, []string{"AllowInBand", "RequestAuthenticator"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.opts.Wire.Factory = handshakeFactory{}
			handler, err := websocket.New(t.Context(), tc.opts)
			if err == nil || handler != nil {
				t.Fatalf("expected invalid options, got handler %v, error %v", handler, err)
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not name %s", err, want)
				}
			}
		})
	}
}

func TestWebSocketRequestAuthenticationChecksOrigin(t *testing.T) {
	admitted := make(chan struct{}, 1)
	srv, _ := endpoint(t, websocket.Options{
		RequestAuthenticator: func(context.Context, *http.Request) bool {
			admitted <- struct{}{}
			return true
		},
	}, false)
	c, resp, err := dial(t, srv, &ws.DialOptions{HTTPHeader: http.Header{"Origin": {"https://other.example"}}})
	if c != nil || err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin upgrade was not refused: %v (%v)", resp, err)
	}
	_ = resp.Body.Close()
	select {
	case <-admitted:
	default:
		t.Fatal("the request authenticator was not called before origin rejection")
	}
}

func TestWebSocketBrowserAuthentication(t *testing.T) {
	srv, done := endpoint(t, websocket.Options{AllowInBand: true}, false)
	const auth = `{"jsonrpc":"2.0","id":1,"method":"poo/authenticate","params":{"scheme":"ticket","credentials":{"ticket":"correct"}}}`
	_, resp, err := dial(t, srv, &ws.DialOptions{HTTPHeader: http.Header{"Origin": {"https://other.example"}}})
	if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin upgrade was not refused: %v (%v)", resp, err)
	}
	_ = resp.Body.Close()
	finished(t, done)
	opts := &ws.DialOptions{HTTPHeader: http.Header{"Origin": {srv.URL}}}
	for _, first := range []string{initialize, strings.ReplaceAll(auth, "correct", "wrong"), auth + auth} {
		c, _, err := dial(t, srv, opts)
		if err != nil {
			t.Fatal(err)
		}
		writeText(t, c, first)
		id := "1"
		if first == auth+auth {
			id = "null"
		}
		r := reply(t, c, id)
		if r.Error == nil || r.Error.Data.Code != "unauthenticated" || r.Result != nil {
			t.Fatalf("unexpected pre-auth reply: %+v", r)
		}
		finished(t, done)
	}
	c, _, err := dial(t, srv, opts)
	if err != nil {
		t.Fatal(err)
	}
	success(t, c, "1", auth, nil)
	success(t, c, "1", initialize, nil)
	writeText(t, c, initialize+"\n"+initialize)
	r := reply(t, c, "null")
	if r.Error == nil || r.Error.Data.Code != protocol.DataParseError {
		t.Fatalf("two JSON values in one message were not refused: %+v", r)
	}
}

func TestWebSocketAllowsConfiguredBrowserOrigin(t *testing.T) {
	const origin = "https://browser.example"
	srv, _ := endpoint(t, websocket.Options{
		AllowInBand:    true,
		OriginPatterns: []string{origin},
	}, false)
	c, _, err := dial(t, srv, &ws.DialOptions{HTTPHeader: http.Header{"Origin": {origin}}})
	if err != nil {
		t.Fatalf("configured origin was refused: %v", err)
	}
	success(t, c, "1", `{"jsonrpc":"2.0","id":1,"method":"poo/authenticate","params":{"scheme":"token","credentials":"correct"}}`, nil)
	success(t, c, "1", initialize, nil)
}

func TestWebSocketAuthenticationDeadline(t *testing.T) {
	srv, done := endpoint(t, websocket.Options{AllowInBand: true, AuthTimeout: 100 * time.Millisecond}, false)
	if _, _, err := dial(t, srv, nil); err != nil {
		t.Fatal(err)
	}
	finished(t, done)
}

func TestWebSocketShutdownCancelsHeaderAuthentication(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	started := make(chan struct{})
	handler, err := websocket.New(ctx, websocket.Options{
		Wire: wire.Options{Factory: handshakeFactory{}},
		Authenticator: func(ctx context.Context, _ string, _ json.RawMessage) bool {
			close(started)
			<-ctx.Done()
			return true
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan int, 1)
	go func() {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/wire", nil)
		req.Header.Set("Authorization", "Bearer correct")
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		result <- recorder.Code
	}()
	finished(t, started)
	stop()
	select {
	case status := <-result:
		if status != http.StatusServiceUnavailable {
			t.Fatalf("header authentication during shutdown returned %d", status)
		}
	case <-time.After(time.Second):
		t.Fatal("shutdown did not cancel authentication")
	}
}

func TestWebSocketEndpointShutdownIsNotATransportFailure(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	failures := make(chan error, 1)
	handler, err := websocket.New(ctx, websocket.Options{
		Wire:          wire.Options{Factory: handshakeFactory{}},
		Authenticator: testAuth,
		OnError:       func(err error) { failures <- err },
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r)
		close(done)
	}))
	t.Cleanup(srv.Close)
	c, _, err := dial(t, srv, &ws.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer correct"}}})
	if err != nil {
		t.Fatal(err)
	}
	success(t, c, "1", initialize, nil)
	stop()
	finished(t, done)
	select {
	case err := <-failures:
		t.Fatalf("endpoint shutdown reported a transport failure: %v", err)
	default:
	}
}

func TestWebSocketAbruptDisconnectIsATransportFailure(t *testing.T) {
	failures := make(chan error, 1)
	srv, done := endpoint(t, websocket.Options{
		OnError: func(err error) { failures <- err },
	}, false)
	var raw net.Conn
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			c, err := (&net.Dialer{}).DialContext(ctx, network, address)
			if err == nil {
				raw = c
			}
			return c, err
		},
	}
	t.Cleanup(transport.CloseIdleConnections)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	c, _, err := ws.Dial(ctx, srv.URL, &ws.DialOptions{
		HTTPClient: &http.Client{Transport: transport},
		HTTPHeader: http.Header{"Authorization": {"Bearer correct"}},
	})
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.CloseNow() })
	success(t, c, "1", initialize, nil)
	if raw == nil {
		t.Fatal("dial did not capture the underlying connection")
	}
	// Write only part of a masked text frame, then close the socket: the
	// server sees an unexpected EOF, not a clean WebSocket close.
	if _, err := raw.Write([]byte{0x81, 0x84, 1, 2, 3, 4, 0, 0}); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	finished(t, done)
	select {
	case err := <-failures:
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("abrupt disconnect reported %v, want unexpected EOF", err)
		}
	default:
		t.Fatal("abrupt disconnect did not report a transport failure")
	}
}

func TestWebSocketKeepalive(t *testing.T) {
	failures := make(chan error, 1)
	srv, done := endpoint(t, websocket.Options{
		IdleTimeout: time.Second,
		OnError:     func(err error) { failures <- err },
	}, false)
	pings := make(chan struct{}, 8)
	c, _, err := dial(t, srv, &ws.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer correct"}},
		OnPingReceived: func(context.Context, []byte) bool {
			pings <- struct{}{}
			return len(pings) == 1
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, _, err := c.Read(t.Context())
		result <- err
	}()
	finished(t, done)
	if len(pings) != 2 {
		t.Fatalf("got %d pings, want one answered and one missed", len(pings))
	}
	select {
	case <-failures:
	default:
		t.Fatal("missed pong did not report a transport failure")
	}
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("expected disconnection after missing pong")
		}
	case <-time.After(time.Second):
		t.Fatal("client was not disconnected")
	}
}

// A client that stops answering keepalive pings is a transport failure
// for that reason: the read side must not report a bare context
// cancellation.
func TestWebSocketKeepaliveFailureNamesIdleTimeout(t *testing.T) {
	failures := make(chan error, 1)
	srv, done := endpoint(t, websocket.Options{
		IdleTimeout: 100 * time.Millisecond,
		OnError:     func(err error) { failures <- err },
	}, false)
	// The client never reads, so it cannot answer the server's pings.
	if _, _, err := dial(t, srv, &ws.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer correct"}},
	}); err != nil {
		t.Fatal(err)
	}
	finished(t, done)
	select {
	case err := <-failures:
		if err == nil || !strings.Contains(err.Error(), "keepalive") {
			t.Fatalf("transport failure = %v, want it to name the keepalive timeout", err)
		}
		if strings.Contains(err.Error(), "context canceled") {
			t.Fatalf("transport failure = %v, want the keepalive cause rather than a read cancellation", err)
		}
	default:
		t.Fatal("keepalive timeout did not report a transport failure")
	}
}

type largeCatalogFactory struct {
	handshakeFactory
	name string
}

func (f largeCatalogFactory) Models(context.Context, bool) ([]protocol.ModelInfo, error) {
	return []protocol.ModelInfo{{Name: f.name}}, nil
}

// A stalled write that the keepalive tears down reports the idle timeout,
// not whichever read or write cancellation happens to reach wire first.
func TestWebSocketKeepaliveDuringStalledWriteNamesIdleTimeout(t *testing.T) {
	failures := make(chan error, 1)
	srv, done := endpoint(t, websocket.Options{
		Wire:        wire.Options{Factory: largeCatalogFactory{name: strings.Repeat("m", 4<<20)}},
		IdleTimeout: 200 * time.Millisecond,
		OnError:     func(err error) { failures <- err },
	}, false)
	c, _, err := dial(t, srv, &ws.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer correct"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	success(t, c, "1", initialize, nil)
	// The catalog's answer is far larger than the socket's buffers, and
	// the client does not read it: the write stalls while the keepalive
	// misses its pong.
	writeText(t, c, `{"jsonrpc":"2.0","id":2,"method":"models/list","params":{}}`)
	finished(t, done)
	select {
	case err := <-failures:
		if err == nil || !strings.Contains(err.Error(), "keepalive") {
			t.Fatalf("transport failure = %v, want it to name the keepalive timeout", err)
		}
		if strings.Contains(err.Error(), "context canceled") {
			t.Fatalf("transport failure = %v, want the keepalive cause rather than a cancellation", err)
		}
	default:
		t.Fatal("stalled write teardown did not report a transport failure")
	}
}

func TestWebSocketRejectsNonTextAndOversizedMessages(t *testing.T) {
	srv, done := endpoint(t, websocket.Options{ReadLimit: 512}, false)
	for _, input := range []struct {
		kind ws.MessageType
		msg  string
	}{{ws.MessageBinary, initialize}, {ws.MessageText, "\xff"}, {ws.MessageText, strings.Repeat(" ", 513)}} {
		c, _, err := dial(t, srv, &ws.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer correct"}}})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		err = c.Write(ctx, input.kind, []byte(input.msg))
		if err == nil {
			_, _, err = c.Read(ctx)
		}
		if err == nil || ctx.Err() != nil {
			t.Errorf("invalid message did not close the connection: %v", err)
		}
		cancel()
		finished(t, done)
	}
}

func TestWebSocketReattachesAfterDisconnect(t *testing.T) {
	fake := conformance.NewFakeEndpoint(conformance.ScriptedAnswer{Text: "hello"})
	t.Cleanup(fake.Close)
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	if err := fake.WriteSettings(path, "websocket-model", 32768, nil); err != nil {
		t.Fatal(err)
	}
	settings, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	factory, err := server.New(server.Options{
		Settings: settings, WorkingDir: dir, DefaultProfile: "test",
		Profiles:  []profile.Profile{{Name: "test"}},
		Overrides: config.Overrides{SessionMode: "ephemeral"},
	})
	if err != nil {
		t.Fatal(err)
	}
	hub := wire.NewHub()
	t.Cleanup(func() {
		_ = hub.Close()
		_ = hub.Wait(context.Background())
	})
	srv, done := endpoint(t, websocket.Options{Wire: wire.Options{Factory: factory, Hub: hub}}, false)
	open := func() *ws.Conn {
		t.Helper()
		c, _, err := dial(t, srv, &ws.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer correct"}}})
		if err != nil {
			t.Fatal(err)
		}
		var caps protocol.InitializeResult
		success(t, c, "1", initialize, &caps)
		if !caps.Capabilities.Attach {
			t.Fatal("wire did not advertise attach capability")
		}
		return c
	}
	c := open()
	var session protocol.SessionInfo
	success(t, c, "2", `{"jsonrpc":"2.0","id":2,"method":"session/create","params":{"working_dir":`+quote(dir)+`}}`, &session)
	_ = c.CloseNow()
	finished(t, done)
	c = open()
	var attached protocol.AttachResult
	success(t, c, "3", `{"jsonrpc":"2.0","id":3,"method":"session/attach","params":{"session_id":`+quote(session.SessionID)+`}}`, &attached)
	if attached.SessionID != session.SessionID || attached.Opening == 0 {
		t.Fatalf("wrong reattachment: %+v", attached)
	}
}

func quote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
