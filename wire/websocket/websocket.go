// Package websocket serves the wire protocol over authenticated WebSockets.
package websocket

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"
	"unicode/utf8"

	ws "github.com/coder/websocket"
	"github.com/sdougbrown/poo/wire"
)

// Options configure a WebSocket endpoint for a single trust boundary.
type Options struct {
	// Wire configures the protocol. Share a Hub to let clients reattach.
	Wire wire.Options
	// Authenticator checks credentials. Set exactly one of Authenticator and RequestAuthenticator.
	Authenticator Authenticator
	// RequestAuthenticator checks the HTTP request before the upgrade, without credentials.
	RequestAuthenticator RequestAuthenticator
	// AllowInBand lets clients without Authorization authenticate by first message.
	// It requires Authenticator.
	AllowInBand bool
	// OriginPatterns allow browser origins beyond the request host.
	// See github.com/coder/websocket.AcceptOptions for the pattern syntax.
	OriginPatterns []string
	// AuthTimeout limits authentication, including the first message. Default: 5s.
	AuthTimeout time.Duration
	// IdleTimeout closes a connection that stops answering pings. Default: 30s.
	IdleTimeout time.Duration
	// ReadLimit bounds an incoming message. Default: 16 MiB.
	ReadLimit int64
	// OnError receives wire transport failures. Calls can overlap.
	OnError func(error)
}

// conn is the WebSocket connection the endpoint serves, satisfied by *ws.Conn.
type conn interface {
	SetReadLimit(int64)
	Read(context.Context) (ws.MessageType, []byte, error)
	Write(context.Context, ws.MessageType, []byte) error
	Ping(context.Context) error
	CloseNow() error
}

func acceptWebSocket(w http.ResponseWriter, r *http.Request, opts *ws.AcceptOptions) (conn, error) {
	c, err := ws.Accept(w, r, opts)
	if err != nil {
		return nil, err
	}
	return c, nil
}

// New returns a handler to mount on an HTTP/1.1 server. Cancel ctx on shutdown
// to end upgraded connections, which http.Server.Shutdown does not close.
func New(ctx context.Context, opts Options) (http.Handler, error) {
	return newHandler(ctx, opts, acceptWebSocket)
}

func newHandler(ctx context.Context, opts Options, accept func(http.ResponseWriter, *http.Request, *ws.AcceptOptions) (conn, error)) (http.Handler, error) {
	if (opts.Authenticator == nil) == (opts.RequestAuthenticator == nil) {
		return nil, errors.New("wire/websocket: set exactly one of Authenticator and RequestAuthenticator")
	}
	if opts.AllowInBand && opts.RequestAuthenticator != nil {
		return nil, errors.New("wire/websocket: AllowInBand cannot be used with RequestAuthenticator")
	}
	if opts.Wire.Factory == nil {
		return nil, errors.New("wire/websocket: a wire factory is required")
	}
	if opts.AuthTimeout <= 0 {
		opts.AuthTimeout = 5 * time.Second
	}
	if opts.IdleTimeout <= 0 {
		opts.IdleTimeout = 30 * time.Second
	}
	if opts.ReadLimit <= 0 {
		opts.ReadLimit = wire.DefaultQueueBytes
	}
	opts.OriginPatterns = slices.Clone(opts.OriginPatterns)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serve(ctx, opts, accept, w, r)
	}), nil
}

func serve(ctx context.Context, opts Options, accept func(http.ResponseWriter, *http.Request, *ws.AcceptOptions) (conn, error), w http.ResponseWriter, r *http.Request) {
	if ctx.Err() != nil {
		http.Error(w, "the endpoint is shutting down", http.StatusServiceUnavailable)
		return
	}
	inBand := opts.AllowInBand && len(r.Header.Values("Authorization")) == 0
	if !inBand {
		ok := authenticateUpgrade(ctx, opts, r)
		if ctx.Err() != nil {
			http.Error(w, "the endpoint is shutting down", http.StatusServiceUnavailable)
			return
		}
		if !ok {
			status := http.StatusForbidden
			if opts.Authenticator != nil {
				status = http.StatusUnauthorized
				w.Header().Set("WWW-Authenticate", "Bearer")
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(authResponse(json.RawMessage("null"), false))
			return
		}
	}
	c, err := accept(w, r, &ws.AcceptOptions{OriginPatterns: opts.OriginPatterns})
	if err != nil {
		return
	}
	defer func() {
		_ = c.CloseNow()
		if err != nil && opts.OnError != nil && ctx.Err() == nil {
			opts.OnError(err)
		}
	}()
	if inBand {
		c.SetReadLimit(min(opts.ReadLimit, 16<<10))
		authCtx, cancel := context.WithTimeout(ctx, opts.AuthTimeout)
		ok := authenticateMessage(authCtx, opts.Authenticator, c)
		cancel()
		if !ok {
			return
		}
	}
	if ctx.Err() != nil {
		return
	}
	c.SetReadLimit(opts.ReadLimit)
	idleErr := fmt.Errorf("wire/websocket: the client stopped answering keepalive pings (idle timeout %s)", opts.IdleTimeout)
	connCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	go keepalive(connCtx, cancel, idleErr, c, opts.IdleTimeout)
	err = wire.ServeMessages(opts.Wire, func() ([]byte, error) {
		msg, err := readMessage(connCtx, c)
		if err != nil && ctx.Err() != nil {
			return nil, io.EOF
		}
		if err != nil {
			return nil, connectionErr(connCtx, ctx, err)
		}
		return msg, nil
	}, func(msg []byte) error {
		return connectionErr(connCtx, ctx, c.Write(connCtx, ws.MessageText, msg))
	})
}

// connectionErr replaces the bare context cancellation that cancelling
// connCtx causes with its cause, so an idle timeout reports as a keepalive
// failure rather than a read cancellation.
func connectionErr(connCtx, endpointCtx context.Context, err error) error {
	if err == nil || endpointCtx.Err() != nil {
		return err
	}
	if cause := context.Cause(connCtx); cause != nil && !errors.Is(cause, context.Canceled) {
		return cause
	}
	return err
}

func readMessage(ctx context.Context, c conn) ([]byte, error) {
	kind, msg, err := c.Read(ctx)
	if err != nil {
		switch ws.CloseStatus(err) {
		case ws.StatusNormalClosure, ws.StatusGoingAway:
			return nil, io.EOF
		}
		return nil, err
	}
	if kind != ws.MessageText || !utf8.Valid(msg) {
		return nil, errors.New("wire/websocket: expected a UTF-8 text message")
	}
	return msg, nil
}

func keepalive(ctx context.Context, cancel context.CancelCauseFunc, idleErr error, c conn, idle time.Duration) {
	interval := max(time.Nanosecond, idle/2)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pongCtx, stopPong := context.WithCancelCause(ctx)
			timer := time.AfterFunc(interval, func() {
				// Set the connection's cause before the ping context closes
				// the socket, so the stalled writer reports the idle timeout
				// rather than the closed connection it causes.
				cancel(idleErr)
				stopPong(context.DeadlineExceeded)
			})
			err := c.Ping(pongCtx)
			timer.Stop()
			stopPong(nil)
			if err != nil {
				cancel(idleErr)
				return
			}
		}
	}
}
