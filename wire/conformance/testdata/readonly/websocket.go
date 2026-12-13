package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/sdougbrown/poo/wire"
	"github.com/sdougbrown/poo/wire/websocket"
)

// serveWebSocket owns one process per connection, like the stdio fixture.
func serveWebSocket(opts wire.Options) error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer ln.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wireErr error
	handler, err := websocket.New(ctx, websocket.Options{
		Wire: opts,
		Authenticator: func(_ context.Context, scheme string, credentials json.RawMessage) bool {
			return scheme == "token" && string(credentials) == `"conformance"`
		},
		AllowInBand: true,
		OnError:     func(err error) { wireErr = err },
	})
	if err != nil {
		return err
	}
	done := make(chan struct{})
	srv := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handler.ServeHTTP(w, r)
			close(done)
		}),
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			// Force TCP backpressure for the slow-client flows.
			_ = c.(*net.TCPConn).SetWriteBuffer(4096)
			return ctx
		},
	}
	defer srv.Close()
	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(ln) }()
	fmt.Printf("ws://%s\n", ln.Addr())
	select {
	case <-done:
		return wireErr
	case err := <-failed:
		return err
	}
}
