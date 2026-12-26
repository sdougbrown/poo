package websocket

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	ws "github.com/coder/websocket"
	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/protocol"
)

type stubFactory struct{ wire.Factory }

func (stubFactory) Capabilities() protocol.Capabilities { return protocol.Capabilities{} }
func (stubFactory) Profiles() []protocol.ProfileInfo    { return nil }
func (stubFactory) DefaultProfile() string              { return "test" }
func (stubFactory) Roles() protocol.ModelRoles          { return protocol.ModelRoles{} }

type scriptedConn struct {
	read  func(context.Context) (ws.MessageType, []byte, error)
	write func(context.Context, ws.MessageType, []byte) error
	ping  func(context.Context) error
}

func (*scriptedConn) SetReadLimit(int64) {}
func (*scriptedConn) CloseNow() error    { return nil }

func (c *scriptedConn) Read(ctx context.Context) (ws.MessageType, []byte, error) {
	if c.read != nil {
		return c.read(ctx)
	}
	<-ctx.Done()
	return 0, nil, ctx.Err()
}

func (c *scriptedConn) Write(ctx context.Context, kind ws.MessageType, msg []byte) error {
	if c.write != nil {
		return c.write(ctx, kind, msg)
	}
	return nil
}

func (c *scriptedConn) Ping(ctx context.Context) error {
	if c.ping != nil {
		return c.ping(ctx)
	}
	return nil
}

func scriptedHandler(t *testing.T, ctx context.Context, c *scriptedConn, onError func(error)) http.Handler {
	t.Helper()
	handler, err := newHandler(ctx, Options{
		Wire:          wire.Options{Factory: stubFactory{}},
		Authenticator: func(context.Context, string, json.RawMessage) bool { return true },
		OnError:       onError,
	}, func(http.ResponseWriter, *http.Request, *ws.AcceptOptions) (conn, error) {
		return c, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return handler
}

func authorizedRequest(t *testing.T) *http.Request {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/wire", nil)
	req.Header.Set("Authorization", "Bearer correct")
	return req
}

// Shutdown can close the connection while the reader is between coder/websocket
// operations, so the read returns net.ErrClosed without a context error.
func TestShutdownReadErrorIsNotATransportFailure(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	failures := make(chan error, 1)
	started := make(chan struct{})
	c := &scriptedConn{read: func(context.Context) (ws.MessageType, []byte, error) {
		close(started)
		<-ctx.Done()
		return 0, nil, net.ErrClosed
	}}
	handler := scriptedHandler(t, ctx, c, func(err error) { failures <- err })

	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(httptest.NewRecorder(), authorizedRequest(t))
	}()
	<-started
	stop()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("handler stayed open")
	}
	select {
	case err := <-failures:
		t.Fatalf("endpoint shutdown reported a transport failure: %v", err)
	default:
	}
}

// A read failure while the endpoint is live is still a transport failure.
func TestReadErrorIsATransportFailure(t *testing.T) {
	failures := make(chan error, 1)
	disconnect := errors.New("connection reset by peer")
	c := &scriptedConn{read: func(context.Context) (ws.MessageType, []byte, error) {
		return 0, nil, disconnect
	}}
	handler := scriptedHandler(t, t.Context(), c, func(err error) { failures <- err })
	handler.ServeHTTP(httptest.NewRecorder(), authorizedRequest(t))
	select {
	case err := <-failures:
		if !errors.Is(err, disconnect) {
			t.Fatalf("transport failure = %v, want %v", err, disconnect)
		}
	default:
		t.Fatal("read failure did not report a transport failure")
	}
}
